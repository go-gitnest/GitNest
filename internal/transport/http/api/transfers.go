package api

import (
	"net/http"
	"strings"

	"github.com/go-gitnest/GitNest/internal/repository"
)

type transferResponse struct {
	ID                   string `json:"id"`
	RepositoryID         string `json:"repository_id"`
	SourceOwnerID        string `json:"source_owner_id"`
	SourceOrganizationID string `json:"source_organization_id,omitempty"`
	TargetOwnerID        string `json:"target_owner_id,omitempty"`
	TargetOrganizationID string `json:"target_organization_id,omitempty"`
	Status               string `json:"status"`
}

func newTransferResponse(t repository.RepositoryTransfer) transferResponse {
	return transferResponse{ID: t.ID, RepositoryID: t.RepositoryID, SourceOwnerID: t.SourceOwnerID,
		SourceOrganizationID: t.SourceOrganizationID, TargetOwnerID: t.TargetOwnerID,
		TargetOrganizationID: t.TargetOrganizationID, Status: t.Status}
}

// RegisterTransfers adds the repository transfer endpoints. The service owns
// every authorization decision, including who may accept an organization
// transfer and who may cancel one.
func RegisterTransfers(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup, repositories RepositoryService) {
	transfers, ok := repositories.(RepositoryTransferService)
	if !ok {
		return
	}
	initiate := func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		row, _, _, ok := resolveRepository(w, r, accounts, owners, repositories, repository.LevelAdmin)
		if !ok {
			return
		}
		var body struct {
			Target             string `json:"target"`
			TargetOwner        string `json:"target_owner"`
			TargetOrganization string `json:"target_organization"`
			NewOwner           string `json:"new_owner"`
			NewOrganization    string `json:"new_organization"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		targetOwner, targetOrganization := strings.TrimSpace(body.TargetOwner), strings.TrimSpace(body.TargetOrganization)
		if body.NewOwner != "" {
			if targetOwner != "" || targetOrganization != "" || body.NewOrganization != "" {
				writeError(w, http.StatusUnprocessableEntity, "supply one transfer target")
				return
			}
			targetOwner = strings.TrimSpace(body.NewOwner)
		}
		if body.NewOrganization != "" {
			if targetOwner != "" || targetOrganization != "" {
				writeError(w, http.StatusUnprocessableEntity, "supply one transfer target")
				return
			}
			targetOrganization = strings.TrimSpace(body.NewOrganization)
		}
		if body.Target != "" {
			if targetOwner != "" || targetOrganization != "" {
				writeError(w, http.StatusUnprocessableEntity, "supply one transfer target")
				return
			}
			target, err := owners.OwnerByUsername(r.Context(), strings.TrimSpace(body.Target))
			if err != nil {
				writeAPINotFound(w)
				return
			}
			if target.IsOrganization {
				targetOrganization = target.ID
			} else {
				targetOwner = target.ID
			}
		} else if targetOwner != "" || targetOrganization != "" {
			name := targetOwner
			if targetOrganization != "" {
				name = targetOrganization
			}
			target, err := owners.OwnerByUsername(r.Context(), name)
			if err != nil {
				writeAPINotFound(w)
				return
			}
			if target.IsOrganization {
				targetOrganization, targetOwner = target.ID, ""
			} else {
				targetOwner, targetOrganization = target.ID, ""
			}
		}
		transfer, err := transfers.InitiateTransfer(r.Context(), repository.TransferInput{
			Actor: principalFor(user), RepoID: row.ID, TargetOwnerID: targetOwner,
			TargetOrganizationID: targetOrganization, Request: requestContextFor(r),
		})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeAPIJSON(w, http.StatusCreated, false, newTransferResponse(transfer))
	}
	mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/transfer", initiate)
	mux.HandleFunc("PATCH /api/v1/repos/{owner}/{repo}/transfer", initiate)
	if reader, ok := repositories.(RepositoryTransferReadService); ok {
		for _, prefix := range []string{"/api/v1/transfers", "/api/v1/repository-transfers"} {
			mux.HandleFunc("GET "+prefix+"/{transfer}", func(w http.ResponseWriter, r *http.Request) {
				user, _, ok := requireSession(w, r, accounts)
				if !ok {
					return
				}
				transfer, err := reader.ViewTransfer(r.Context(), principalFor(user), r.PathValue("transfer"))
				if err != nil {
					writeDomainError(w, err)
					return
				}
				writeAPIJSON(w, http.StatusOK, false, newTransferResponse(transfer))
			})
		}
	}

	mutate := func(action string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			user, digest, ok := requireSession(w, r, accounts)
			if !ok || !requireCSRF(w, r, digest) {
				return
			}
			transferID := r.PathValue("transfer")
			if transferID == "" {
				writeError(w, http.StatusUnprocessableEntity, "a transfer id is required")
				return
			}
			input := repository.TransferActionInput{Actor: principalFor(user), TransferID: transferID, Request: requestContextFor(r)}
			switch action {
			case "accept":
				if _, err := transfers.AcceptTransfer(r.Context(), input); err != nil {
					writeDomainError(w, err)
					return
				}
			case "decline":
				if err := transfers.DeclineTransfer(r.Context(), input); err != nil {
					writeDomainError(w, err)
					return
				}
			case "cancel":
				if err := transfers.CancelTransfer(r.Context(), input); err != nil {
					writeDomainError(w, err)
					return
				}
			}
			status := map[string]string{"accept": repository.TransferAccepted, "decline": repository.TransferDeclined, "cancel": repository.TransferCanceled}[action]
			writeAPIJSON(w, http.StatusOK, false, map[string]string{"transfer_id": transferID, "status": status})
		}
	}
	for _, prefix := range []string{"/api/v1/transfers", "/api/v1/repository-transfers"} {
		mux.HandleFunc("POST "+prefix+"/{transfer}/accept", mutate("accept"))
		mux.HandleFunc("POST "+prefix+"/{transfer}/decline", mutate("decline"))
		mux.HandleFunc("POST "+prefix+"/{transfer}/cancel", mutate("cancel"))
	}
}
