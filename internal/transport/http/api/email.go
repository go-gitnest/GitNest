package api

import (
	"errors"
	"net/http"

	"github.com/go-gitnest/GitNest/internal/notifications"
	"github.com/go-gitnest/GitNest/internal/repository"
)

func registerEmailSettingsRoutes(mux *http.ServeMux, accounts AccountService, service *notifications.Service) {
	settings := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		user, digest, ok := requireSession(w, r, accounts)
		if !ok {
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !requireCSRF(w, r, digest) {
			return
		}
		actor := repository.User(user.ID, user.IsAdmin)
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			found, err := service.GetEmailSettings(r.Context(), actor)
			if err != nil {
				writeEmailError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, found)
			return
		}
		var change notifications.EmailSettingsChange
		if !decodeJSON(w, r, &change) {
			return
		}
		found, err := service.UpdateEmailSettings(r.Context(), actor, change)
		if err != nil {
			writeEmailError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, found)
	}
	for _, path := range []string{
		"/api/v1/user/email-settings", "/api/v1/user/settings/email",
		"/api/v1/user/settings/notifications", "/api/v1/user/notifications",
		"/api/v1/user/notifications/email",
	} {
		mux.HandleFunc("GET "+path, settings)
		mux.HandleFunc("HEAD "+path, settings)
		mux.HandleFunc("PATCH "+path, settings)
		mux.HandleFunc("PUT "+path, settings)
	}
}

// RegisterEmailRoutes adds the public signed-link contracts. The action links
// do not require a session, but their scope is authenticated by the HMAC token
// in the notifications service.
func RegisterEmailRoutes(mux *http.ServeMux, accounts AccountService, service *notifications.Service, signer *notifications.LinkSigner) {
	mux.HandleFunc("GET /email/unsubscribe", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if signer == nil {
			writeError(w, http.StatusServiceUnavailable, "email links are not configured")
			return
		}
		err := service.UnsubscribeToken(r.Context(), signer, r.URL.Query().Get("token"))
		if err != nil {
			writeEmailLinkError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "unsubscribed"})
	})

	// Inbound mail parsing is intentionally out of scope. This endpoint verifies
	// a reply token and returns its thread contract so a later mail adapter can
	// hand the verified scope to the comment service.
	mux.HandleFunc("GET /email/reply", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if signer == nil {
			writeError(w, http.StatusServiceUnavailable, "email links are not configured")
			return
		}
		link, err := signer.Verify(r.URL.Query().Get("token"))
		if err != nil || link.Purpose != "reply" {
			writeEmailLinkError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"thread_id": link.ThreadID, "reply_supported": false})
	})
}

func writeEmailError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, notifications.ErrSignInRequired):
		writeError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, notifications.ErrInvalidEmailSettings):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		writeDomainError(w, err)
	}
}

func writeEmailLinkError(w http.ResponseWriter, err error) {
	if errors.Is(err, notifications.ErrExpiredLink) {
		writeError(w, http.StatusGone, "the email link has expired")
		return
	}
	writeError(w, http.StatusBadRequest, "the email link is not valid")
}
