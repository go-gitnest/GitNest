package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/go-gitnest/GitNest/internal/identity"
)

type sshKeyResponse struct {
	ID          string     `json:"id"`
	Title       string     `json:"title"`
	Key         string     `json:"key"`
	Type        string     `json:"key_type"`
	Fingerprint string     `json:"fingerprint"`
	CreatedAt   time.Time  `json:"created_at"`
	LastUsedAt  *time.Time `json:"last_used_at"`
	RevokedAt   *time.Time `json:"revoked_at"`
}

func sshKeyView(key identity.SSHKey) sshKeyResponse {
	return sshKeyResponse{
		ID: key.ID, Title: key.Title, Key: key.PublicKey, Type: key.Type, Fingerprint: key.Fingerprint,
		CreatedAt: key.CreatedAt, LastUsedAt: key.LastUsedAt, RevokedAt: key.RevokedAt,
	}
}

// RegisterSSHKeys mounts the signed-in account's SSH key collection.
func RegisterSSHKeys(mux *http.ServeMux, accounts AccountService, keys *identity.SSHKeyService) {
	mux.HandleFunc("GET /api/v1/user/keys", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		actor, _, ok := requireSession(w, r, accounts)
		if !ok {
			return
		}
		found, err := keys.List(r.Context(), actor)
		if err != nil {
			writeSSHKeyError(w, err)
			return
		}
		views := make([]sshKeyResponse, 0, len(found))
		for _, key := range found {
			views = append(views, sshKeyView(key))
		}
		writeJSON(w, http.StatusOK, views)
	})
	mux.HandleFunc("POST /api/v1/user/keys", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		actor, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		var input struct {
			Title string `json:"title"`
			Key   string `json:"key"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		created, err := keys.Register(r.Context(), actor, input.Title, input.Key, requestContextFor(r))
		if err != nil {
			writeSSHKeyError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, sshKeyView(created))
	})
	mux.HandleFunc("DELETE /api/v1/user/keys/{key}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		actor, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		if err := keys.Revoke(r.Context(), actor, r.PathValue("key"), requestContextFor(r)); err != nil {
			writeSSHKeyError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func writeSSHKeyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, identity.ErrInvalidSSHKey):
		writeError(w, http.StatusUnprocessableEntity, err.Error(), FieldError{Field: "key", Code: "invalid", Message: err.Error()})
	case errors.Is(err, identity.ErrInvalidSSHKeyTitle):
		writeError(w, http.StatusUnprocessableEntity, err.Error(), FieldError{Field: "title", Code: "invalid", Message: err.Error()})
	case errors.Is(err, identity.ErrDuplicateSSHKey):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, identity.ErrSSHKeyNotFound):
		writeError(w, http.StatusNotFound, "not found")
	default:
		writeDomainError(w, err)
	}
}
