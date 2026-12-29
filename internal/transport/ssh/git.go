package ssh

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-gitnest/GitNest/internal/gittransport"
	"github.com/go-gitnest/GitNest/internal/identity"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/repository"
	cryptossh "golang.org/x/crypto/ssh"
)

type gitCommand struct {
	service platformgit.Service
	level   repository.Level
	timeout time.Duration
	owner   string
	repo    string
}

func parseCommand(command string) (gitCommand, bool) {
	if len(command) > 256 {
		return gitCommand{}, false
	}
	separator := strings.IndexAny(command, " \t")
	if separator < 0 {
		return gitCommand{}, false
	}
	var parsed gitCommand
	switch command[:separator] {
	case "git-upload-pack":
		parsed.service = platformgit.ServiceUploadPack
		parsed.level = repository.LevelRead
		parsed.timeout = platformgit.DefaultFetchTimeout
	case "git-receive-pack":
		parsed.service = platformgit.ServiceReceivePack
		parsed.level = repository.WriteLevel()
		parsed.timeout = platformgit.DefaultPushTimeout
	default:
		return gitCommand{}, false
	}
	path := strings.Trim(command[separator:], " \t")
	// Git quotes its remote path. The owner and repository name grammar
	// excludes characters that require escaping inside the quotes.
	if len(path) >= 2 && (path[0] == '\'' || path[0] == '"') && path[len(path)-1] == path[0] {
		path = path[1 : len(path)-1]
	}
	owner, name, ok := strings.Cut(path, "/")
	name = strings.TrimSuffix(name, ".git")
	if !ok || identity.ValidateUsername(owner) != nil || repository.ValidateName(name) != nil {
		return gitCommand{}, false
	}
	parsed.owner, parsed.repo = owner, name
	return parsed, true
}

func (s *Server) runGit(ctx context.Context, channel cryptossh.Channel, path string, repo repository.Repository, actor repository.Principal, command gitCommand, protocol string, workers *sync.WaitGroup) {
	stdin, input, err := os.Pipe()
	if err != nil {
		finish(channel, "Git operation unavailable")
		return
	}
	defer func() {
		_ = stdin.Close()
		_ = input.Close()
	}()
	request := platformgit.Request{
		Service: command.service, RepositoryPath: path, Stdin: stdin, Stdout: channel,
		Limits: platformgit.Limits{Timeout: command.timeout},
	}
	if protocol != "" {
		request.Environment = map[string]string{"GIT_PROTOCOL": protocol}
	}
	push := command.service == platformgit.ServiceReceivePack
	if push {
		request.Config = []string{
			"receive.maxInputSize=" + strconv.FormatInt(gittransport.MaxObjectBytes, 10),
			"core.hooksPath=" + os.DevNull,
		}
	} else {
		request.Options = []string{"--strict"}
	}

	var refused atomic.Bool
	var journalFailed atomic.Bool
	var completion struct {
		sync.Mutex
		stopped bool
		publish func() error
	}
	// The pipe lets the child exit while the SSH reader is still waiting for
	// input. The SSH channel close and connection deadline release that reader.
	workers.Go(func() {
		defer input.Close()
		var source io.Reader = channel
		if push {
			var commands []gittransport.RefCommand
			var ok bool
			source, commands, ok = pushInput(source)
			if !ok {
				refused.Store(true)
				return
			}
			if s.pushEvents != nil {
				publish, err := s.pushEvents.Begin(ctx, repo, actor, commands)
				if err != nil {
					journalFailed.Store(true)
					return
				}
				completion.Lock()
				if completion.stopped {
					completion.Unlock()
					_ = publish()
					return
				}
				completion.publish = publish
				completion.Unlock()
			}
		}
		_, _ = io.Copy(input, source)
	})
	result, err := s.runner.Run(ctx, request)
	completion.Lock()
	completion.stopped = true
	publish := completion.publish
	completion.Unlock()
	if publish != nil {
		if err := publish(); err != nil {
			slog.Warn("SSH push journal will be retried", "repository_id", repo.ID)
		}
	}
	switch {
	case journalFailed.Load():
		finish(channel, "push recording is temporarily unavailable")
	case refused.Load():
		finish(channel, "push contains invalid or unsupported ref updates")
	case err != nil || !result.Satisfied():
		slog.Debug("SSH Git operation failed", "service", command.service, "exit_code", result.ExitCode)
		finish(channel, "Git operation failed")
	default:
		finish(channel, "")
	}
}

// Receive-pack advertises refs before the client sends its commands. Validate
// the command section before handing any incoming bytes to the child.
func pushInput(source io.Reader) (io.Reader, []gittransport.RefCommand, bool) {
	bounded := io.LimitReader(source, gittransport.MaxPushBytes)
	commands, replay, err := gittransport.ReadCommandSection(bounded)
	if err != nil || len(commands) > gittransport.MaxRefsPerPush {
		return nil, nil, false
	}
	for _, command := range commands {
		if gittransport.ValidateRefCommand(command) != nil {
			return nil, nil, false
		}
	}
	return io.MultiReader(bytes.NewReader(replay), bounded), commands, true
}

func finish(channel cryptossh.Channel, message string) {
	var status struct{ Code uint32 }
	if message != "" {
		_, _ = io.WriteString(channel.Stderr(), message+"\n")
		status.Code = 1
	}
	_, _ = channel.SendRequest("exit-status", false, cryptossh.Marshal(status))
}
