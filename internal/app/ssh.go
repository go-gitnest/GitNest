package app

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"

	"github.com/go-gitnest/GitNest/internal/config"
	"github.com/go-gitnest/GitNest/internal/gittransport"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/organizations"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/postgres"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/repository"
	gitssh "github.com/go-gitnest/GitNest/internal/transport/ssh"
	"golang.org/x/crypto/ssh"
)

// RunSSH starts the standalone Git-over-SSH listener.
func RunSSH(ctx context.Context, cfg config.Config) error {
	if cfg.SSHHostKeyPath == "" {
		return fmt.Errorf("%s must be set to run Git over SSH", config.EnvSSHHostKeyPath)
	}
	privateKey, err := os.ReadFile(cfg.SSHHostKeyPath)
	if err != nil {
		return fmt.Errorf("read the host key at %s: %w", config.EnvSSHHostKeyPath, err)
	}
	signer, err := ssh.ParsePrivateKey(privateKey)
	if err != nil {
		return fmt.Errorf("%s must point to an unencrypted SSH private host key", config.EnvSSHHostKeyPath)
	}

	db, err := postgres.Open(ctx, cfg.DatabaseURL, DatabaseSettings(cfg))
	if err != nil {
		return err
	}
	defer db.Close()
	identityStore := identity.NewPostgresStore(db.DB)
	accounts := identity.NewService(identityStore, identity.Argon2idHasher{})
	keys := identity.NewSSHKeyService(identityStore)
	orgs := organizations.NewService(organizations.NewPostgresStore(db.DB))
	owners := ownerLookup{accounts: accounts, orgs: orgs}
	repositories := repository.NewService(repository.NewPostgresStore(db.DB)).WithOrganizationAccess(orgs)
	repositoryStore := repository.NewPostgresStore(db.DB)
	layout, err := storage.NewLayout(cfg.RepoRoot, cfg.TmpRoot)
	if err != nil {
		return err
	}
	runner, err := platformgit.NewRunner("git", layout, gitConcurrency())
	if err != nil {
		return fmt.Errorf("prepare the Git command runner: %w", err)
	}
	deployKeys := repository.NewDeployKeyService(repositoryStore, repositories)
	server := gitssh.NewServer(signer, keys, owners, repositories, layout, runner).WithDeployKeys(deployKeys)
	if pushEvents, pushErr := gittransport.NewPushEvents(db.DB, layout, runner.Binary()); pushErr == nil {
		server.WithPushEvents(pushEvents)
	} else {
		return fmt.Errorf("prepare SSH push event journal: %w", pushErr)
	}
	var network net.ListenConfig
	listener, err := network.Listen(ctx, "tcp", cfg.SSHListen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", config.EnvSSHListen, err)
	}
	slog.Info("serving Git over SSH", "address", listener.Addr().String())
	return server.Serve(ctx, listener)
}
