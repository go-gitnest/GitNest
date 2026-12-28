package repository

import (
	"context"
	"errors"
	"testing"

	"github.com/go-gitnest/GitNest/internal/audit"
)

type transferTestStore struct {
	*fakeStore
	transfers map[string]RepositoryTransfer
	taken     bool
}

func newTransferTestStore() *transferTestStore {
	return &transferTestStore{fakeStore: newFakeStore(), transfers: map[string]RepositoryTransfer{}}
}

func (f *transferTestStore) TransferNameTaken(context.Context, string, string, string, string) (bool, error) {
	return f.taken, nil
}

func (f *transferTestStore) CreateTransfer(_ context.Context, n NewRepositoryTransfer, event audit.Event) (RepositoryTransfer, error) {
	if err := f.record(event); err != nil {
		return RepositoryTransfer{}, err
	}
	transfer := RepositoryTransfer{ID: n.ID, RepositoryID: n.RepositoryID, SourceOwnerID: n.SourceOwnerID,
		SourceOrganizationID: n.SourceOrganizationID, TargetOwnerID: n.TargetOwnerID,
		TargetOrganizationID: n.TargetOrganizationID, InitiatedBy: n.InitiatedBy, Status: TransferPending}
	f.transfers[n.ID] = transfer
	return transfer, nil
}

func (f *transferTestStore) FindTransfer(_ context.Context, id string) (RepositoryTransfer, error) {
	transfer, ok := f.transfers[id]
	if !ok {
		return RepositoryTransfer{}, ErrTransferNotFound
	}
	return transfer, nil
}

func (f *transferTestStore) AcceptTransfer(_ context.Context, id string, event audit.Event) (Repository, error) {
	transfer, err := f.FindTransfer(context.Background(), id)
	if err != nil {
		return Repository{}, err
	}
	if transfer.Status != TransferPending {
		return Repository{}, ErrTransferNotPending
	}
	for i, row := range f.repositories {
		if row.ID != transfer.RepositoryID {
			continue
		}
		if transfer.TargetOwnerID != "" {
			f.repositories[i].OwnerID = transfer.TargetOwnerID
		}
		f.repositories[i].OrganizationID = transfer.TargetOrganizationID
		if err := f.record(event); err != nil {
			return Repository{}, err
		}
		transfer.Status = TransferAccepted
		f.transfers[id] = transfer
		return f.repositories[i], nil
	}
	return Repository{}, ErrNotFound
}

func (f *transferTestStore) finishTransfer(id string, status string, event audit.Event) error {
	transfer, err := f.FindTransfer(context.Background(), id)
	if err != nil {
		return err
	}
	if transfer.Status != TransferPending {
		return ErrTransferNotPending
	}
	if err := f.record(event); err != nil {
		return err
	}
	transfer.Status = status
	f.transfers[id] = transfer
	return nil
}

func (f *transferTestStore) DeclineTransfer(_ context.Context, id string, event audit.Event) error {
	return f.finishTransfer(id, TransferDeclined, event)
}

func (f *transferTestStore) CancelTransfer(_ context.Context, id string, event audit.Event) error {
	return f.finishTransfer(id, TransferCanceled, event)
}

func (f *transferTestStore) SetTemplate(_ context.Context, repoID string, value bool, event audit.Event) (Repository, error) {
	for i, row := range f.repositories {
		if row.ID == repoID {
			if err := f.record(event); err != nil {
				return Repository{}, err
			}
			f.repositories[i].IsTemplate = value
			return f.repositories[i], nil
		}
	}
	return Repository{}, ErrNotFound
}

type templateTestStorage struct{ copiedFrom, copiedTo string }

func (f *templateTestStorage) CopyRepository(_ context.Context, from, to string) error {
	f.copiedFrom, f.copiedTo = from, to
	return nil
}

func TestTransferServiceDeniedTargetAndAcceptanceState(t *testing.T) {
	store := newTransferTestStore()
	service := NewService(store)
	owner := User("owner", false)
	target := User("target", false)
	created, err := service.Create(context.Background(), CreateInput{Actor: owner, OwnerID: owner.UserID, Name: "repo"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	transfer, err := service.InitiateTransfer(context.Background(), TransferInput{Actor: owner, RepoID: created.ID, TargetOwnerID: target.UserID})
	if err != nil {
		t.Fatalf("initiate: %v", err)
	}
	if _, err := service.AcceptTransfer(context.Background(), TransferActionInput{Actor: User("intruder", false), TransferID: transfer.ID}); !errors.Is(err, ErrTransferTargetOnly) {
		t.Fatalf("intruder acceptance = %v, want ErrTransferTargetOnly", err)
	}
	accepted, err := service.AcceptTransfer(context.Background(), TransferActionInput{Actor: target, TransferID: transfer.ID})
	if err != nil {
		t.Fatalf("target acceptance: %v", err)
	}
	if accepted.OwnerID != target.UserID || store.transfers[transfer.ID].Status != TransferAccepted {
		t.Fatalf("accepted owner/status = %q/%q", accepted.OwnerID, store.transfers[transfer.ID].Status)
	}
	if _, err := service.AcceptTransfer(context.Background(), TransferActionInput{Actor: target, TransferID: transfer.ID}); !errors.Is(err, ErrTransferNotPending) {
		t.Fatalf("second acceptance = %v, want ErrTransferNotPending", err)
	}
}

func TestTemplateServiceCopiesContentAndRequiresReadableTemplate(t *testing.T) {
	store := newTransferTestStore()
	storage := &templateTestStorage{}
	service := NewService(store).WithTemplateStorage(storage)
	owner := User("owner", false)
	other := User("other", false)
	template, err := service.Create(context.Background(), CreateInput{Actor: owner, OwnerID: owner.UserID, Name: "template"})
	if err != nil {
		t.Fatalf("create template source: %v", err)
	}
	if _, err := service.SetTemplate(context.Background(), SetTemplateInput{Actor: owner, RepoID: template.ID, IsTemplate: true}); err != nil {
		t.Fatalf("mark template: %v", err)
	}
	created, err := service.Create(context.Background(), CreateInput{Actor: owner, OwnerID: owner.UserID, Name: "generated", TemplateRepositoryID: template.ID})
	if err != nil {
		t.Fatalf("create from template: %v", err)
	}
	if storage.copiedFrom != template.StorageID || storage.copiedTo != created.StorageID {
		t.Fatalf("copy = %q -> %q, want %q -> %q", storage.copiedFrom, storage.copiedTo, template.StorageID, created.StorageID)
	}
	if _, err := service.Create(context.Background(), CreateInput{Actor: other, OwnerID: other.UserID, Name: "denied", TemplateRepositoryID: template.ID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unreadable template = %v, want ErrNotFound", err)
	}
}
