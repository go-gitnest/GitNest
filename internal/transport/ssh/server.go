// Package ssh serves Git over SSH using account keys and repository permissions.
package ssh

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/go-gitnest/GitNest/internal/gittransport"
	"github.com/go-gitnest/GitNest/internal/identity"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/repository"
	cryptossh "golang.org/x/crypto/ssh"
)

const (
	handshakeTimeout    = 10 * time.Second
	sessionDrainTimeout = 5 * time.Second
	connectionLimit     = 128
)

type accountKeys interface {
	CheckSSHKey(context.Context, cryptossh.PublicKey) error
	UseSSHKey(context.Context, cryptossh.PublicKey) (identity.User, error)
}

type deployKeys interface {
	CheckDeployKey(context.Context, cryptossh.PublicKey) error
	UseDeployKey(context.Context, cryptossh.PublicKey) (repository.Principal, error)
}

type ownerLookup interface {
	OwnerByUsername(context.Context, string) (identity.User, error)
}

type repositoryAccess interface {
	ResolveAndRequire(context.Context, repository.Principal, string, string, repository.Level) (repository.Repository, repository.Level, error)
}

type gitRunner interface {
	Run(context.Context, platformgit.Request) (platformgit.Result, error)
}

type Server struct {
	config       cryptossh.ServerConfig
	keys         accountKeys
	deployKeys   deployKeys
	owners       ownerLookup
	repositories repositoryAccess
	layout       *storage.Layout
	runner       gitRunner
	pushEvents   *gittransport.PushEvents
}

func (s *Server) WithDeployKeys(keys deployKeys) *Server {
	s.deployKeys = keys
	return s
}

func (s *Server) WithPushEvents(events *gittransport.PushEvents) *Server {
	s.pushEvents = events
	return s
}

func NewServer(hostKey cryptossh.Signer, keys accountKeys, owners ownerLookup, repositories repositoryAccess, layout *storage.Layout, runner gitRunner) *Server {
	server := &Server{
		keys: keys, owners: owners, repositories: repositories, layout: layout, runner: runner,
		config: cryptossh.ServerConfig{
			PublicKeyAuthAlgorithms: cryptossh.SupportedAlgorithms().PublicKeyAuths,
		},
	}
	server.config.AddHostKey(hostKey)
	return server
}

// Serve owns the listener and closes connections and their Git operations on shutdown.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	var connections sync.WaitGroup
	defer func() {
		cancel()
		stop()
		_ = listener.Close()
		connections.Wait()
	}()
	slots := make(chan struct{}, connectionLimit)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case slots <- struct{}{}:
			connections.Go(func() {
				defer func() { <-slots }()
				s.serveConnection(ctx, conn)
			})
		default:
			_ = conn.Close()
		}
	}
}

func (s *Server) serveConnection(ctx context.Context, conn net.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	authCtx, cancelAuth := context.WithTimeout(ctx, handshakeTimeout)
	deadline, _ := authCtx.Deadline()
	_ = conn.SetDeadline(deadline)
	config := s.config
	var principal repository.Principal
	config.PublicKeyCallback = func(metadata cryptossh.ConnMetadata, key cryptossh.PublicKey) (*cryptossh.Permissions, error) {
		if metadata.User() != "git" {
			return nil, identity.ErrInvalidCredentials
		}
		if s.deployKeys != nil {
			err := s.deployKeys.CheckDeployKey(authCtx, key)
			if err == nil {
				return &cryptossh.Permissions{Extensions: map[string]string{"key_kind": "deploy"}}, nil
			}
			if !errors.Is(err, identity.ErrInvalidCredentials) {
				return nil, identity.ErrInvalidCredentials
			}
		}
		if s.keys == nil || s.keys.CheckSSHKey(authCtx, key) != nil {
			return nil, identity.ErrInvalidCredentials
		}
		return nil, nil
	}
	config.VerifiedPublicKeyCallback = func(_ cryptossh.ConnMetadata, key cryptossh.PublicKey, offered *cryptossh.Permissions, _ string) (*cryptossh.Permissions, error) {
		var err error
		if offered != nil && offered.Extensions["key_kind"] == "deploy" {
			principal, err = s.deployKeys.UseDeployKey(authCtx, key)
		} else {
			var user identity.User
			user, err = s.keys.UseSSHKey(authCtx, key)
			principal = repository.PrincipalForUser(user)
		}
		if err != nil {
			return nil, identity.ErrInvalidCredentials
		}
		return nil, nil
	}
	authenticated, channels, requests, err := cryptossh.NewServerConn(conn, &config)
	cancelAuth()
	if err != nil {
		return
	}
	_ = conn.SetDeadline(time.Now().Add(platformgit.DefaultStallTimeout))
	go cryptossh.DiscardRequests(requests)
	go func() {
		_ = authenticated.Wait()
		cancel()
	}()

	var session sync.WaitGroup
	defer session.Wait()
	accepted := false
	for incoming := range channels {
		if accepted || incoming.ChannelType() != "session" || len(incoming.ExtraData()) != 0 {
			_ = incoming.Reject(cryptossh.Prohibited, "channel not supported")
			continue
		}
		channel, requests, err := incoming.Accept()
		if err != nil {
			continue
		}
		accepted = true
		session.Go(func() {
			s.serveSession(ctx, conn, channel, requests, principal)
		})
	}
}

func (s *Server) serveSession(ctx context.Context, conn net.Conn, channel cryptossh.Channel, requests <-chan *cryptossh.Request, principal repository.Principal) {
	var input sync.WaitGroup
	defer input.Wait()
	defer func() {
		// Let the client acknowledge channel close and disconnect before TCP is
		// closed. Closing with SSH messages still inbound can reset the socket.
		_ = conn.SetDeadline(time.Now().Add(sessionDrainTimeout))
		_ = channel.CloseWrite()
		_ = channel.Close()
	}()
	var protocol string
	for request := range requests {
		switch request.Type {
		case "env":
			var env struct{ Name, Value string }
			valid := cryptossh.Unmarshal(request.Payload, &env) == nil && env.Name == "GIT_PROTOCOL" &&
				(env.Value == "version=0" || env.Value == "version=1" || env.Value == "version=2")
			if valid {
				protocol = env.Value
			}
			_ = request.Reply(valid, nil)
		case "exec":
			go cryptossh.DiscardRequests(requests)
			var exec struct{ Command string }
			if cryptossh.Unmarshal(request.Payload, &exec) != nil {
				_ = request.Reply(false, nil)
				return
			}
			command, valid := parseCommand(exec.Command)
			_ = request.Reply(valid, nil)
			if valid {
				s.dispatch(ctx, conn, channel, principal, command, protocol, &input)
			}
			return
		default:
			_ = request.Reply(false, nil)
		}
	}
}

func (s *Server) dispatch(ctx context.Context, conn net.Conn, channel cryptossh.Channel, principal repository.Principal, command gitCommand, protocol string, input *sync.WaitGroup) {
	lookupCtx, cancelLookup := context.WithTimeout(ctx, handshakeTimeout)
	defer cancelLookup()
	owner, err := s.owners.OwnerByUsername(lookupCtx, command.owner)
	if err != nil {
		finish(channel, "repository not found")
		return
	}
	served, _, err := s.repositories.ResolveAndRequire(lookupCtx, principal, owner.ID, command.repo, command.level)
	if err != nil {
		finish(channel, "repository not found")
		return
	}
	path, err := s.layout.RepositoryPath(served.StorageID)
	if err != nil {
		slog.Warn("invalid SSH repository storage path", "repository_id", served.ID)
		finish(channel, "repository unavailable")
		return
	}
	cancelLookup()

	ctx, cancel := context.WithTimeout(ctx, command.timeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	s.runGit(ctx, channel, path, served, principal, command, protocol, input)
}
