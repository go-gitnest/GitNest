package ssh

import (
	"context"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/identity"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
	cryptossh "golang.org/x/crypto/ssh"
)

func TestGitClonePushAndFetchOverSSH(t *testing.T) {
	git := os.Getenv("GITNEST_TEST_GIT_BIN")
	if git == "" {
		git = "git"
	}
	if _, err := exec.LookPath(git); err != nil {
		if slices.Contains(strings.Split(os.Getenv("GITNEST_TEST_REQUIRE"), ","), "git") {
			t.Fatalf("Git transport tests require %q: %v", git, err)
		}
		t.Skipf("Git client unavailable: %v", err)
	}
	if _, err := exec.LookPath("ssh"); err != nil {
		if slices.Contains(strings.Split(os.Getenv("GITNEST_TEST_REQUIRE"), ","), "git") {
			t.Fatalf("Git transport tests require OpenSSH: %v", err)
		}
		t.Skipf("OpenSSH client unavailable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	layout := sshFixtureLayout(t)
	owner := identity.User{ID: "alice-id"}
	row := repository.Repository{ID: "demo-id", OwnerID: owner.ID, StorageID: uuid.NewString(), Visibility: repository.VisibilityPrivate}
	path, err := layout.EnsureRepository(row.StorageID)
	if err != nil {
		t.Fatal(err)
	}
	working := t.TempDir()
	env := append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	gitCommand := func(args ...string) (string, error) {
		command := exec.CommandContext(ctx, git, args...)
		command.Env = env
		command.Dir = working
		out, err := command.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := gitCommand(args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return out
	}
	run("init", "--bare", "--quiet", "--initial-branch=main", path)
	tree := run("-C", path, "mktree")
	commit := run("-C", path, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit-tree", tree, "-m", "initial")
	run("-C", path, "update-ref", "refs/heads/main", commit)

	host, _ := sshFixtureKey(t)
	client, private := sshFixtureKey(t)
	keys := &testKeys{publicKey: client.PublicKey(), owner: owner}
	repos := repository.NewService(testRepositories{repos: map[string]repository.Repository{"demo": row}})
	runner, err := platformgit.NewRunner(git, layout, 2)
	if err != nil {
		t.Fatal(err)
	}
	address := openSSHListener(t, NewServer(host, keys, testOwner{owner.ID}, repos, layout, runner))
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	keyBlock, err := cryptossh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(working, "client-key")
	knownHosts := filepath.Join(working, "known_hosts")
	configPath := filepath.Join(working, "ssh_config")
	for path, content := range map[string][]byte{
		keyPath:    pem.EncodeToMemory(keyBlock),
		knownHosts: []byte("[127.0.0.1]:" + port + " " + string(cryptossh.MarshalAuthorizedKey(host.PublicKey()))),
		configPath: fmt.Appendf(nil, "Host gitnest-test\nHostName 127.0.0.1\nPort %s\nIdentityFile \"%s\"\nUserKnownHostsFile \"%s\"\nStrictHostKeyChecking yes\nIdentitiesOnly yes\nBatchMode yes\n", port, filepath.ToSlash(keyPath), filepath.ToSlash(knownHosts)),
	} {
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	quotedConfig := "'" + strings.ReplaceAll(filepath.ToSlash(configPath), "'", "'\\''") + "'"
	env = append(env, "GIT_SSH_COMMAND=ssh -F "+quotedConfig, "GIT_SSH_VARIANT=ssh")

	clone := filepath.Join(working, "clone")
	env = append(env, "GIT_TRACE_PACKET=1")
	trace := run("-c", "protocol.version=2", "clone", "git@gitnest-test:alice/demo.git", clone)
	env = env[:len(env)-1]
	if !strings.Contains(trace, "< version 2") {
		t.Fatalf("clone did not negotiate Git protocol v2:\n%s", trace)
	}
	if got := run("-C", clone, "rev-parse", "HEAD"); got != commit {
		t.Fatalf("clone HEAD = %s, want %s (clone output %s)", got, commit, trace)
	}
	run("-C", clone, "push", "origin", "HEAD:refs/heads/ssh-push")
	run("-C", clone, "push", "origin", "HEAD:refs/heads/ssh-push")
	if got := run("-C", path, "rev-parse", "refs/heads/ssh-push"); got != commit {
		t.Fatalf("pushed head = %s, want %s", got, commit)
	}
	run("-C", clone, "update-ref", "-d", "refs/remotes/origin/ssh-push")
	run("-C", clone, "fetch", "origin")
	if got := run("-C", clone, "rev-parse", "origin/ssh-push"); got != commit {
		t.Fatalf("fetched head = %s, want %s", got, commit)
	}
	if out, err := gitCommand("-C", clone, "push", "origin", "HEAD:refs/pull/1/head"); err == nil || !strings.Contains(out, "push contains invalid or unsupported ref updates") {
		t.Fatalf("reserved ref push = %q, %v", out, err)
	}
	if out := run("-C", path, "for-each-ref", "refs/pull"); out != "" {
		t.Fatalf("ref was created in the reserved namespace: %s", out)
	}
	run("-C", path, "fsck", "--strict")
}
