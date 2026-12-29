package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/config"
	"github.com/go-gitnest/GitNest/internal/notifications"
	"github.com/go-gitnest/GitNest/internal/organizations"
	platformgit "github.com/go-gitnest/GitNest/internal/platform/git"
	"github.com/go-gitnest/GitNest/internal/platform/mail"
	"github.com/go-gitnest/GitNest/internal/platform/postgres"
	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/go-gitnest/GitNest/internal/webhooks"
)

// RunWorker runs the durable background workers: the e-mail dispatcher and
// the pull-request merge workers. The sender is constructed at the
// infrastructure boundary and the dispatcher itself remains testable with
// an injected fake.
//
// The merge workers are not optional decoration. A merge whose conflict
// computation has not run is refused as mergeability-unknown, and an
// auto-merge intent or queue entry only ever acts when the automation
// worker evaluates it — so an instance that serves the pull-request API
// without this process can open pull requests it can never merge.
func RunWorker(ctx context.Context, cfg config.Config) error {
	db, err := postgres.Open(ctx, cfg.DatabaseURL, DatabaseSettings(cfg))
	if err != nil {
		return err
	}
	defer db.Close()

	mergeWorkers, err := newMergeWorkers(cfg, db.DB)
	if err != nil {
		return err
	}
	loops := []func(context.Context) error{mergeWorkers.run}
	webhookKey := webhookSecretKey(cfg.SecretKey, cfg.DataDir)
	webhookCipher, err := webhooks.NewSecretCipher(webhookKey[:])
	if err != nil {
		return fmt.Errorf("prepare webhook worker secret protection: %w", err)
	}
	webhookWorker := webhooks.NewWorker(db.DB, webhookCipher, webhooks.NewHTTPClient(nil))
	loops = append(loops, func(ctx context.Context) error { return webhookWorker.Run(ctx, workerInterval) })

	// E-mail is the optional half: an instance without SMTP configured
	// still needs its merge workers, so an unset SMTP host skips the
	// dispatcher instead of refusing to start. A configured but invalid
	// SMTP setup is still a startup error, as before.
	if strings.TrimSpace(cfg.SMTP.Host) == "" {
		slog.Default().Warn("SMTP is not configured; the e-mail dispatcher is disabled, merge workers still run")
	} else {
		sender, err := mail.NewSMTPSender(cfg.SMTP)
		if err != nil {
			return err
		}
		signer, err := emailLinkSigner(cfg)
		if err != nil {
			return err
		}
		dispatcher := notifications.NewDispatcher(db.DB, sender).WithSigner(signer, cfg.PublicURL)
		loops = append(loops, func(ctx context.Context) error {
			return dispatcher.Run(ctx, workerInterval)
		})
	}

	// The loops share one context: the first transient failure cancels
	// the rest and is returned for the supervisor to restart, on the
	// dispatcher's existing contract. Every job a loop holds is
	// durable, so the restart neither loses nor duplicates work.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failures := make(chan error, len(loops))
	for _, loop := range loops {
		go func() { failures <- loop(ctx) }()
	}
	err = <-failures
	cancel()
	for range len(loops) - 1 {
		<-failures
	}
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// workerInterval is the pass cadence every background loop here shares.
const workerInterval = 5 * time.Second

// mergeWorkers pairs the two pull-request workers over one merge service.
type mergeWorkers struct {
	mergeability *pullrequest.MergeabilityWorker
	automation   *pullrequest.MergeAutomationWorker
}

// newMergeWorkers constructs the merge service the workers drain, wired
// the way the serving process wires it: the same repository service
// answers access questions, and the same inbox fans out the linked-issue
// closures a worker merge performs. The scratch area is ensured but never
// cleaned here: the serving process owns that sweep, and removing another
// process's in-flight temporary data would corrupt its work.
func newMergeWorkers(cfg config.Config, db *sql.DB) (*mergeWorkers, error) {
	layout, err := storage.NewLayout(cfg.RepoRoot, cfg.TmpRoot)
	if err != nil {
		return nil, err
	}
	if err := layout.EnsureTmpRoot(); err != nil {
		return nil, err
	}
	runner, err := platformgit.NewRunner("git", layout, gitConcurrency())
	if err != nil {
		return nil, fmt.Errorf("prepare the Git command runner: %w", err)
	}
	organizationStore := organizations.NewPostgresStore(db)
	repositoryStore := repository.NewPostgresStore(db)
	repositories := repository.NewService(repositoryStore).
		WithOrganizationAccess(organizations.NewService(organizationStore)).
		WithTemplateStorage(layout)
	inbox := notifications.NewService(db, func(tx *sql.Tx) notifications.RepositoryAccess {
		return repository.NewService(repositoryStore.WithAccessTransaction(tx)).
			WithOrganizationAccess(organizations.NewService(organizationStore.WithAccessTransaction(tx)))
	})
	store := pullrequest.NewPostgresStore(db).WithNotifications(inbox)
	service := pullrequest.NewMergeService(repositories, store, runner, layout)
	return &mergeWorkers{
		mergeability: pullrequest.NewMergeabilityWorker(service),
		automation:   pullrequest.NewMergeAutomationWorker(service),
	}, nil
}

// run drains both workers in one loop, mergeability first in every pass:
// a conflict computation that finishes in this pass is visible to the
// automation evaluation that follows it, instead of the automation
// waiting a full interval on a state that is no longer unknown. A
// transient pass failure is returned for the supervisor to restart, on
// the e-mail dispatcher's contract.
func (w *mergeWorkers) run(ctx context.Context) error {
	for {
		if err := w.mergeability.ProcessOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		if err := w.automation.ProcessOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(workerInterval):
		}
	}
}

func emailLinkSigner(cfg config.Config) (*notifications.LinkSigner, error) {
	key := []byte(cfg.SecretKey)
	if len(key) == 0 {
		path := filepath.Join(cfg.DataDir, "email-link.key")
		if stored, err := os.ReadFile(path); err == nil {
			key = stored
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read the e-mail link signing key: %w", err)
		} else {
			key = make([]byte, 32)
			if _, err := rand.Read(key); err != nil {
				return nil, fmt.Errorf("generate the e-mail link signing key: %w", err)
			}
			if err := os.MkdirAll(cfg.DataDir, 0700); err != nil {
				return nil, fmt.Errorf("prepare the e-mail link signing key directory: %w", err)
			}
			file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				if errors.Is(err, os.ErrExist) {
					key, err = os.ReadFile(path)
				}
				if err != nil {
					return nil, fmt.Errorf("store the e-mail link signing key: %w", err)
				}
			} else {
				if _, err := file.Write(key); err != nil {
					_ = file.Close()
					return nil, fmt.Errorf("store the e-mail link signing key: %w", err)
				}
				if err := file.Close(); err != nil {
					return nil, fmt.Errorf("close the e-mail link signing key: %w", err)
				}
			}
		}
	}
	if len(key) == 0 {
		return nil, errors.New("the e-mail link signing key is empty")
	}
	return notifications.NewLinkSigner(key, 7*time.Hour*24)
}
