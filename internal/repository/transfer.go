package repository

import (
	"context"
	"strings"

	"github.com/go-gitnest/GitNest/internal/audit"
)

// SetTemplate marks or unmarks a repository. The repository administrator is
// the only actor allowed to change this setting, and the audit record shares
// the store transaction with the flag update.
func (s *Service) SetTemplate(ctx context.Context, input SetTemplateInput) (Repository, error) {
	found, _, err := s.Require(ctx, input.Actor, input.RepoID, LevelAdmin)
	if err != nil {
		return Repository{}, err
	}
	store, ok := s.store.(TemplateStore)
	if !ok {
		return Repository{}, ErrTemplateUnavailable
	}
	if found.IsTemplate == input.IsTemplate {
		return found, ErrNoChange
	}
	action := audit.ActionRepoTemplateEnabled
	if !input.IsTemplate {
		action = audit.ActionRepoTemplateDisabled
	}
	event := s.event(input.Actor, input.Request, action, found.ID)
	event.Detail = map[string]any{"is_template": audit.Change{From: found.IsTemplate, To: input.IsTemplate}}
	return store.SetTemplate(ctx, found.ID, input.IsTemplate, event)
}

// InitiateTransfer records a pending transfer. Ownership and the immutable
// storage identifier stay unchanged until the target explicitly accepts.
func (s *Service) InitiateTransfer(ctx context.Context, input TransferInput) (RepositoryTransfer, error) {
	if (input.TargetOwnerID == "") == (input.TargetOrganizationID == "") {
		return RepositoryTransfer{}, ErrTransferTarget
	}
	found, _, err := s.Require(ctx, input.Actor, input.RepoID, LevelAdmin)
	if err != nil {
		return RepositoryTransfer{}, err
	}
	if found.OwnerID == input.TargetOwnerID && found.OrganizationID == input.TargetOrganizationID {
		return RepositoryTransfer{}, ErrTransferTarget
	}
	store, ok := s.store.(TransferStore)
	if !ok {
		return RepositoryTransfer{}, ErrTransferUnavailable
	}
	taken, err := store.TransferNameTaken(ctx, input.TargetOwnerID, input.TargetOrganizationID, FoldName(found.Name), found.ID)
	if err != nil {
		return RepositoryTransfer{}, err
	}
	if taken {
		return RepositoryTransfer{}, ErrNameTaken
	}
	id := newID()
	event := s.event(input.Actor, input.Request, audit.ActionRepoTransferRequested, found.ID)
	event.Detail = map[string]any{
		"target_owner_id":        input.TargetOwnerID,
		"target_organization_id": input.TargetOrganizationID,
	}
	if found.OrganizationID != "" {
		event.Detail["organization_id"] = found.OrganizationID
	}
	return store.CreateTransfer(ctx, NewRepositoryTransfer{
		ID: id, RepositoryID: found.ID, SourceOwnerID: found.OwnerID,
		SourceOrganizationID: found.OrganizationID, TargetOwnerID: input.TargetOwnerID,
		TargetOrganizationID: input.TargetOrganizationID, InitiatedBy: input.Actor.UserID,
	}, event)
}

// GetTransfer returns durable transfer state for an acceptance page or API
// client. It does not grant access to the repository itself.
func (s *Service) GetTransfer(ctx context.Context, id string) (RepositoryTransfer, error) {
	store, ok := s.store.(TransferStore)
	if !ok {
		return RepositoryTransfer{}, ErrTransferUnavailable
	}
	return store.FindTransfer(ctx, id)
}

// ViewTransfer exposes transfer state only to the receiving owner or a source
// repository administrator. The UUID is an identifier, not a read capability.
func (s *Service) ViewTransfer(ctx context.Context, actor Principal, id string) (RepositoryTransfer, error) {
	transfer, err := s.GetTransfer(ctx, id)
	if err != nil {
		return RepositoryTransfer{}, err
	}
	if actor.UserID == transfer.TargetOwnerID {
		return transfer, nil
	}
	if transfer.TargetOrganizationID != "" {
		if err := s.authorizeTransferTarget(ctx, actor, transfer); err == nil {
			return transfer, nil
		}
	}
	if _, _, err := s.Require(ctx, actor, transfer.RepositoryID, LevelAdmin); err != nil {
		return RepositoryTransfer{}, ErrTransferNotFound
	}
	return transfer, nil
}

// AcceptTransfer changes ownership after checking that the actor is the target
// user or an owner of the target organization. The store repeats the collision
// check while locking the transfer and repository, closing the acceptance race.
func (s *Service) AcceptTransfer(ctx context.Context, input TransferActionInput) (Repository, error) {
	store, ok := s.store.(TransferStore)
	if !ok {
		return Repository{}, ErrTransferUnavailable
	}
	transfer, err := store.FindTransfer(ctx, input.TransferID)
	if err != nil {
		return Repository{}, err
	}
	if transfer.Status != TransferPending {
		return Repository{}, ErrTransferNotPending
	}
	if err := s.authorizeTransferTarget(ctx, input.Actor, transfer); err != nil {
		return Repository{}, err
	}
	event := s.event(input.Actor, input.Request, audit.ActionRepoTransferred, transfer.RepositoryID)
	event.Detail = map[string]any{"transfer_id": transfer.ID, "target_organization_id": transfer.TargetOrganizationID}
	return store.AcceptTransfer(ctx, transfer.ID, event)
}

// DeclineTransfer lets only the receiving owner reject a pending transfer.
func (s *Service) DeclineTransfer(ctx context.Context, input TransferActionInput) error {
	store, ok := s.store.(TransferStore)
	if !ok {
		return ErrTransferUnavailable
	}
	transfer, err := store.FindTransfer(ctx, input.TransferID)
	if err != nil {
		return err
	}
	if transfer.Status != TransferPending {
		return ErrTransferNotPending
	}
	if err := s.authorizeTransferTarget(ctx, input.Actor, transfer); err != nil {
		return err
	}
	event := s.event(input.Actor, input.Request, audit.ActionRepoTransferRejected, transfer.RepositoryID)
	event.Detail = map[string]any{"transfer_id": transfer.ID}
	return store.DeclineTransfer(ctx, transfer.ID, event)
}

// CancelTransfer lets a source owner or repository administrator cancel a
// pending transfer before acceptance.
func (s *Service) CancelTransfer(ctx context.Context, input TransferActionInput) error {
	store, ok := s.store.(TransferStore)
	if !ok {
		return ErrTransferUnavailable
	}
	transfer, err := store.FindTransfer(ctx, input.TransferID)
	if err != nil {
		return err
	}
	if transfer.Status != TransferPending {
		return ErrTransferNotPending
	}
	if _, _, err := s.Require(ctx, input.Actor, transfer.RepositoryID, LevelAdmin); err != nil {
		return err
	}
	event := s.event(input.Actor, input.Request, audit.ActionRepoTransferRejected, transfer.RepositoryID)
	event.Detail = map[string]any{"transfer_id": transfer.ID}
	return store.CancelTransfer(ctx, transfer.ID, event)
}

func (s *Service) authorizeTransferTarget(ctx context.Context, actor Principal, transfer RepositoryTransfer) error {
	if actor.IsAnonymous() {
		return ErrTransferTargetOnly
	}
	if transfer.TargetOwnerID != "" {
		if actor.UserID != transfer.TargetOwnerID {
			return ErrTransferTargetOnly
		}
		return nil
	}
	if transfer.TargetOrganizationID == "" || s.organizationAccess == nil {
		return ErrTransferTargetOnly
	}
	level, member, err := s.organizationAccess.RepositoryLevel(ctx, transfer.TargetOrganizationID, actor.UserID)
	if err != nil {
		return err
	}
	if !member || !level.Allows(LevelOwner) {
		return ErrTransferTargetOnly
	}
	return nil
}

// TransferStatus is a small helper for transports that need to validate a
// status in a response without importing storage details.
func TransferStatus(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case TransferPending, TransferAccepted, TransferDeclined, TransferCanceled:
		return true
	default:
		return false
	}
}
