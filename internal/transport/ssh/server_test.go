package ssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/identity"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
	cryptossh "golang.org/x/crypto/ssh"
)

type testKeys struct {
	publicKey cryptossh.PublicKey
	owner     identity.User
	used      atomic.Int32
}

func (keys *testKeys) CheckSSHKey(_ context.Context, key cryptossh.PublicKey) error {
	if cryptossh.FingerprintSHA256(key) != cryptossh.FingerprintSHA256(keys.publicKey) {
		return identity.ErrInvalidCredentials
	}
	return nil
}

func (keys *testKeys) UseSSHKey(ctx context.Context, key cryptossh.PublicKey) (identity.User, error) {
	if err := keys.CheckSSHKey(ctx, key); err != nil {
		return identity.User{}, err
	}
	keys.used.Add(1)
	return keys.owner, nil
}

type testOwner struct{ id string }

func (o testOwner) OwnerByUsername(_ context.Context, username string) (identity.User, error) {
	if !strings.EqualFold(username, "alice") {
		return identity.User{}, identity.ErrInvalidCredentials
	}
	return identity.User{ID: o.id}, nil
}

type testRepositories struct {
	repository.Store
	repos map[string]repository.Repository
	roles map[string]repository.Level
}

func (r testRepositories) FindByOwnerAndFoldedName(_ context.Context, ownerID, name string) (repository.Repository, error) {
	if found, ok := r.repos[name]; ok && found.OwnerID == ownerID {
		return found, nil
	}
	return repository.Repository{}, repository.ErrNotFound
}

func (r testRepositories) RoleFor(_ context.Context, repoID, _ string) (repository.Level, bool, error) {
	role, ok := r.roles[repoID]
	return role, ok, nil
}

type runnerFunc func(context.Context, platformgit.Request) (platformgit.Result, error)

func (run runnerFunc) Run(ctx context.Context, request platformgit.Request) (platformgit.Result, error) {
	return run(ctx, request)
}

func sshFixtureKey(t *testing.T) (cryptossh.Signer, ed25519.PrivateKey) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := cryptossh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return signer, private
}

func sshFixtureLayout(t *testing.T) *storage.Layout {
	t.Helper()
	root := t.TempDir()
	layout, err := storage.NewLayout(filepath.Join(root, "repos"), filepath.Join(root, "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	return layout
}

func openSSHListener(t *testing.T, server *Server) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("SSH server: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("SSH server did not stop")
		}
	})
	return listener.Addr().String()
}

func dialSSH(address string, config *cryptossh.ClientConfig) (*cryptossh.Client, error) {
	conn, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	client, channels, requests, err := cryptossh.NewClientConn(conn, address, config)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return cryptossh.NewClient(client, channels, requests), nil
}

func mustDialSSH(t *testing.T, address string, host, user cryptossh.Signer) *cryptossh.Client {
	t.Helper()
	client, err := dialSSH(address, &cryptossh.ClientConfig{
		User: "git", HostKeyCallback: cryptossh.FixedHostKey(host.PublicKey()), Auth: []cryptossh.AuthMethod{cryptossh.PublicKeys(user)},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestSSHAcceptsOnlyGitCommandsAndRepositoryNames(t *testing.T) {
	for _, test := range []struct {
		command  string
		service  platformgit.Service
		required repository.Level
	}{
		{"git-upload-pack 'Alice/my-rep.o.git'", platformgit.ServiceUploadPack, repository.LevelRead},
		{"git-receive-pack Alice/my-rep.o", platformgit.ServiceReceivePack, repository.LevelWrite},
		{"git-upload-pack \"Alice/my-rep.o.git\"", platformgit.ServiceUploadPack, repository.LevelRead},
	} {
		command, ok := parseCommand(test.command)
		if !ok || command.service != test.service || command.level != test.required || command.owner != "Alice" || command.repo != "my-rep.o" {
			t.Errorf("parseCommand(%q) = %+v, %t", test.command, command, ok)
		}
	}
	for _, command := range []string{"sh", "git-upload-archive alice/repo", "git-upload-pack", "git-upload-pack alice/repo extra"} {
		if _, ok := parseCommand(command); ok {
			t.Errorf("accepted %q", command)
		}
	}
	for _, path := range []string{
		"../repo", "alice/..", "alice/../repo", "alice/./repo", "/alice/repo", "//alice/repo", "alice//repo",
		"alice/repo/", "C:/alice/repo", "~/alice/repo", "alice%2frepo", "alice/%2e%2e", "alice/%252e%252e",
		"alice\\repo", "alice/repo;echo", "alice/$(echo)", "alice/repo\x00", "alice/repo\n", "alice/'repo'", "alice/.git",
	} {
		if _, ok := parseCommand("git-upload-pack '" + path + "'"); ok {
			t.Errorf("accepted %q", path)
		}
	}
}

func TestSSHRejectsNonGitRequestsAndAuthentication(t *testing.T) {
	host, _ := sshFixtureKey(t)
	key, _ := sshFixtureKey(t)
	unknown, _ := sshFixtureKey(t)
	keys := &testKeys{publicKey: key.PublicKey(), owner: identity.User{ID: "alice-id"}}
	var started atomic.Int32
	runner := runnerFunc(func(context.Context, platformgit.Request) (platformgit.Result, error) {
		started.Add(1)
		return platformgit.Result{}, nil
	})
	address := openSSHListener(t, NewServer(host, keys, testOwner{keys.owner.ID}, repository.NewService(testRepositories{}), sshFixtureLayout(t), runner))
	for _, test := range []struct {
		user string
		auth []cryptossh.AuthMethod
	}{
		{user: "git"},
		{user: "git", auth: []cryptossh.AuthMethod{cryptossh.Password("password")}},
		{user: "git", auth: []cryptossh.AuthMethod{cryptossh.PublicKeys(unknown)}},
		{user: "alice", auth: []cryptossh.AuthMethod{cryptossh.PublicKeys(key)}},
	} {
		client, err := dialSSH(address, &cryptossh.ClientConfig{
			User: test.user, Auth: test.auth, HostKeyCallback: cryptossh.FixedHostKey(host.PublicKey()),
		})
		if err == nil {
			_ = client.Close()
			t.Fatalf("unauthorized client %s authenticated", test.user)
		}
	}
	if keys.used.Load() != 0 {
		t.Fatal("a refused client recorded a key use")
	}

	client := mustDialSSH(t, address, host, key)
	if ok, _, err := client.SendRequest("tcpip-forward", true, cryptossh.Marshal(struct {
		Host string
		Port uint32
	}{"127.0.0.1", 0})); err != nil || ok {
		t.Fatalf("remote forwarding reply = %t, %v", ok, err)
	}
	if forward, err := client.Dial("tcp", "127.0.0.1:22"); err == nil {
		_ = forward.Close()
		t.Fatal("direct TCP forwarding was accepted")
	}
	channel, requests, err := client.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer channel.Close()
	go cryptossh.DiscardRequests(requests)
	pty := cryptossh.Marshal(struct {
		Term                         string
		Columns, Rows, Width, Height uint32
		Modes                        string
	}{"xterm", 80, 24, 640, 480, "\x00"})
	for _, request := range []struct {
		name    string
		payload []byte
	}{
		{name: "shell"},
		{name: "pty-req", payload: pty},
		{name: "auth-agent-req@openssh.com"},
		{name: "subsystem", payload: cryptossh.Marshal(struct{ Name string }{"sftp"})},
		{name: "env", payload: cryptossh.Marshal(struct{ Name, Value string }{"PATH", "/bin"})},
	} {
		if ok, err := channel.SendRequest(request.name, true, request.payload); err != nil || ok {
			t.Errorf("%s reply = %t, %v", request.name, ok, err)
		}
	}
	if ok, err := channel.SendRequest("exec", true, cryptossh.Marshal(struct{ Command string }{"git-upload-pack 'alice/../repo'"})); err != nil || ok {
		t.Errorf("invalid command reply = %t, %v", ok, err)
	}
	if started.Load() != 0 || keys.used.Load() != 1 {
		t.Errorf("started %d processes and recorded %d key uses", started.Load(), keys.used.Load())
	}
}

func TestSSHGatesReadAndWriteThroughRepositoryService(t *testing.T) {
	host, _ := sshFixtureKey(t)
	key, _ := sshFixtureKey(t)
	keys := &testKeys{publicKey: key.PublicKey(), owner: identity.User{ID: "reader-id"}}
	readable := repository.Repository{ID: "readable-id", OwnerID: "alice-id", StorageID: uuid.NewString(), Visibility: repository.VisibilityPrivate}
	private := repository.Repository{ID: "private-id", OwnerID: "alice-id", StorageID: uuid.NewString(), Visibility: repository.VisibilityPrivate}
	repos := repository.NewService(testRepositories{
		repos: map[string]repository.Repository{"readable": readable, "private": private},
		roles: map[string]repository.Level{readable.ID: repository.LevelRead},
	})
	layout := sshFixtureLayout(t)
	started := make(chan platformgit.Request, 4)
	runner := runnerFunc(func(_ context.Context, request platformgit.Request) (platformgit.Result, error) {
		started <- request
		_, err := io.WriteString(request.Stdout, "git output")
		return platformgit.Result{}, err
	})
	address := openSSHListener(t, NewServer(host, keys, testOwner{"alice-id"}, repos, layout, runner))
	for _, command := range []string{"git-upload-pack alice/private.git", "git-receive-pack alice/readable", "git-upload-pack alice/missing"} {
		client := mustDialSSH(t, address, host, key)
		session, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		out, err := session.CombinedOutput(command)
		if err == nil || string(out) != "repository not found\n" {
			t.Errorf("%s = %q, %v", command, out, err)
		}
	}
	if len(started) != 0 {
		t.Fatalf("ran Git for %d denied operations", len(started))
	}
	client := mustDialSSH(t, address, host, key)
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Setenv("GIT_PROTOCOL", "version=2"); err != nil {
		t.Fatal(err)
	}
	if out, err := session.CombinedOutput("git-upload-pack 'Alice/Readable.git'"); err != nil || string(out) != "git output" {
		t.Fatalf("allowed Git operation = %q, %v", out, err)
	}
	request := <-started
	wantPath, err := layout.RepositoryPath(readable.StorageID)
	if err != nil || request.Service != platformgit.ServiceUploadPack || request.RepositoryPath != wantPath || request.Environment["GIT_PROTOCOL"] != "version=2" {
		t.Fatalf("dispatched service %q on %q with %v, want upload-pack on %q with protocol v2", request.Service, request.RepositoryPath, request.Environment, wantPath)
	}
}
