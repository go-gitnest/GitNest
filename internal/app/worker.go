package app

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/go-gitnest/GitNest/internal/config"
	"github.com/go-gitnest/GitNest/internal/notifications"
	"github.com/go-gitnest/GitNest/internal/platform/mail"
	"github.com/go-gitnest/GitNest/internal/platform/postgres"
)

// RunWorker runs the durable e-mail dispatcher. The sender is constructed at
// the infrastructure boundary and the dispatcher itself remains testable with
// an injected fake.
func RunWorker(ctx context.Context, cfg config.Config) error {
	db, err := postgres.Open(ctx, cfg.DatabaseURL, DatabaseSettings(cfg))
	if err != nil {
		return err
	}
	defer db.Close()
	sender, err := mail.NewSMTPSender(cfg.SMTP)
	if err != nil {
		return err
	}
	signer, err := emailLinkSigner(cfg)
	if err != nil {
		return err
	}
	dispatcher := notifications.NewDispatcher(db.DB, sender).WithSigner(signer, cfg.PublicURL)
	err = dispatcher.Run(ctx, 5*time.Second)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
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
