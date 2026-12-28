package repository_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/platform/storage"
	"github.com/go-gitnest/GitNest/internal/repository"
)

func TestRepositoryTransferRequiresAcceptanceAndPreservesStorage(t *testing.T) {
	w := newWorld(t)
	repo := w.create(t, "transfer-me", repository.VisibilityPrivate)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	pending, err := w.service.InitiateTransfer(ctx, repository.TransferInput{
		Actor: w.owner, RepoID: repo.ID, TargetOwnerID: w.otherID,
	})
	if err != nil {
		t.Fatalf("initiate transfer: %v", err)
	}
	if pending.Status != repository.TransferPending {
		t.Fatalf("status = %q, want pending", pending.Status)
	}
	unchanged, _, err := w.service.ResolveByID(ctx, w.owner, repo.ID)
	if err != nil || unchanged.OwnerID != w.ownerID {
		t.Fatalf("before acceptance owner = %q, err %v", unchanged.OwnerID, err)
	}
	if _, err := w.service.AcceptTransfer(ctx, repository.TransferActionInput{Actor: repository.User(w.ownerID, false), TransferID: pending.ID}); !errors.Is(err, repository.ErrTransferTargetOnly) {
		t.Fatalf("source accepted transfer with %v, want target-only refusal", err)
	}
	accepted, err := w.service.AcceptTransfer(ctx, repository.TransferActionInput{Actor: w.other, TransferID: pending.ID})
	if err != nil {
		t.Fatalf("accept transfer: %v", err)
	}
	if accepted.OwnerID != w.otherID || accepted.StorageID != repo.StorageID {
		t.Fatalf("accepted repository = owner %q, storage %q, want owner %q and unchanged storage %q", accepted.OwnerID, accepted.StorageID, w.otherID, repo.StorageID)
	}
	if _, err := w.service.AcceptTransfer(ctx, repository.TransferActionInput{Actor: w.other, TransferID: pending.ID}); !errors.Is(err, repository.ErrTransferNotPending) {
		t.Fatalf("second acceptance = %v, want ErrTransferNotPending", err)
	}
}

func TestRepositoryTransferChecksTargetCollisionAtInitiation(t *testing.T) {
	w := newWorld(t)
	w.create(t, "same-name", repository.VisibilityPrivate)
	second := w.create(t, "other-name", repository.VisibilityPrivate)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	if _, err := w.service.InitiateTransfer(ctx, repository.TransferInput{Actor: w.owner, RepoID: second.ID, TargetOwnerID: w.otherID}); err != nil {
		// The target account has no same-name repository yet. This call is the
		// allowed path and establishes the pending row used by the collision case.
		t.Fatalf("initiate transfer: %v", err)
	}
	// A second repository with the source name under the target is created by
	// the target account, then a new source attempts the move.
	targetRepo, err := w.service.Create(ctx, repository.CreateInput{Actor: w.other, OwnerID: w.otherID, Name: "collision", Visibility: repository.VisibilityPrivate})
	if err != nil {
		t.Fatalf("create target repository: %v", err)
	}
	source, err := w.service.Create(ctx, repository.CreateInput{Actor: w.owner, OwnerID: w.ownerID, Name: "collision", Visibility: repository.VisibilityPrivate})
	if err != nil {
		t.Fatalf("create source repository: %v", err)
	}
	if _, err := w.service.InitiateTransfer(ctx, repository.TransferInput{Actor: w.owner, RepoID: source.ID, TargetOwnerID: w.otherID}); !errors.Is(err, repository.ErrNameTaken) {
		t.Fatalf("collision initiation = %v, want ErrNameTaken (target %s)", err, targetRepo.ID)
	}
}

func TestRepositoryTemplateCopiesOnlyBareContentAndRequiresReadAccess(t *testing.T) {
	w := newWorld(t)
	layout, err := storage.NewLayout(filepath.Join(t.TempDir(), "repos"), filepath.Join(t.TempDir(), "tmp"))
	if err != nil {
		t.Fatalf("new layout: %v", err)
	}
	w.service.WithTemplateStorage(layout)
	source := w.create(t, "starter", repository.VisibilityPrivate)
	sourcePath, err := layout.EnsureRepository(source.StorageID)
	if err != nil {
		t.Fatalf("ensure source: %v", err)
	}
	contentPath := filepath.Join(sourcePath, "HEAD")
	if err := os.WriteFile(contentPath, []byte("ref: refs/heads/main\n"), 0o640); err != nil {
		t.Fatalf("seed source: %v", err)
	}
	if _, err := w.service.SetTemplate(context.Background(), repository.SetTemplateInput{Actor: w.owner, RepoID: source.ID, IsTemplate: true}); err != nil {
		t.Fatalf("mark template: %v", err)
	}
	created, err := w.service.Create(context.Background(), repository.CreateInput{Actor: w.owner, OwnerID: w.ownerID, Name: "from-starter", TemplateRepositoryID: source.ID})
	if err != nil {
		t.Fatalf("create from template: %v", err)
	}
	targetPath, err := layout.RepositoryPath(created.StorageID)
	if err != nil {
		t.Fatalf("target path: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(targetPath, "HEAD"))
	if err != nil || string(got) != "ref: refs/heads/main\n" {
		t.Fatalf("copied content = %q, err %v", got, err)
	}
	if _, err := w.service.Create(context.Background(), repository.CreateInput{Actor: w.other, OwnerID: w.otherID, Name: "denied-from-starter", TemplateRepositoryID: source.ID}); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("unreadable template creation = %v, want ErrNotFound", err)
	}
}
