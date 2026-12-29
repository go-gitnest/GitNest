package api

import (
	"errors"
	"math"
	"net/http"
	"strconv"

	"github.com/go-gitnest/GitNest/internal/notifications"
	"github.com/go-gitnest/GitNest/internal/repository"
)

func RegisterNotifications(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup, repos RepositoryService, service *notifications.Service) {
	registerEmailSettingsRoutes(mux, accounts, service)
	const inbox = "/api/v1/notifications"
	const thread = inbox + "/{thread_id}"
	withSession := func(handle func(http.ResponseWriter, *http.Request, repository.Principal)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			w.Header().Set("Vary", "Cookie, Authorization")
			user, digest, ok := requireSession(w, r, accounts)
			if !ok {
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead && !requireCSRF(w, r, digest) {
				return
			}
			handle(w, r, principalFor(user))
		}
	}

	mux.HandleFunc("GET "+inbox, withSession(func(w http.ResponseWriter, r *http.Request, actor repository.Principal) {
		var unread bool
		if raw := r.URL.Query().Get("unread"); raw != "" {
			var err error
			unread, err = strconv.ParseBool(raw)
			if err != nil {
				writeError(w, http.StatusUnprocessableEntity, "unread must be a boolean")
				return
			}
		}
		page, ok := notificationPagination(w, r)
		if !ok {
			return
		}
		found, err := service.List(r.Context(), actor, unread, page.perPage, page.offset())
		if err != nil {
			writeNotificationError(w, err)
			return
		}
		if link := linkHeader(r, page, found.HasMore); link != "" {
			w.Header().Set("Link", link)
		}
		writeNotificationJSON(w, found.Threads)
	}))
	mux.HandleFunc("PUT "+inbox, withSession(func(w http.ResponseWriter, r *http.Request, actor repository.Principal) {
		if err := service.MarkAllRead(r.Context(), actor); err != nil {
			writeNotificationError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("GET "+thread, withSession(func(w http.ResponseWriter, r *http.Request, actor repository.Principal) {
		page, ok := notificationPagination(w, r)
		if !ok {
			return
		}
		found, err := service.GetThread(r.Context(), actor, r.PathValue("thread_id"), page.perPage, page.offset())
		if err != nil {
			writeNotificationError(w, err)
			return
		}
		if link := linkHeader(r, page, found.HasMore); link != "" {
			w.Header().Set("Link", link)
		}
		writeNotificationJSON(w, found)
	}))
	mux.HandleFunc("PATCH "+thread, withSession(func(w http.ResponseWriter, r *http.Request, actor repository.Principal) {
		if err := service.MarkRead(r.Context(), actor, r.PathValue("thread_id")); err != nil {
			writeNotificationError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	byThread := withSession(func(w http.ResponseWriter, r *http.Request, actor repository.Principal) {
		notificationSubscription(w, r, service, actor, notifications.Target{ThreadID: r.PathValue("thread_id")})
	})
	byIssue := withSession(func(w http.ResponseWriter, r *http.Request, actor repository.Principal) {
		number, ok := issueNumber(w, r)
		if !ok {
			return
		}
		row, _, _, ok := resolveRepository(w, r, accounts, owners, repos, repository.LevelNone)
		if !ok {
			return
		}
		notificationSubscription(w, r, service, actor, notifications.Target{RepositoryID: row.ID, Number: number})
	})
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		mux.HandleFunc(method+" "+thread+"/subscription", byThread)
		mux.HandleFunc(method+" "+inbox+"/threads/{thread_id}/subscription", byThread)
		mux.HandleFunc(method+" /api/v1/repos/{owner}/{repo}/issues/{number}/subscription", byIssue)
	}
}

func notificationPagination(w http.ResponseWriter, r *http.Request) (pagination, bool) {
	page, err := parsePagination(r)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return pagination{}, false
	}
	if page.page-1 > math.MaxInt/page.perPage {
		writeError(w, http.StatusUnprocessableEntity, "page is too large")
		return pagination{}, false
	}
	return page, true
}

func notificationSubscription(w http.ResponseWriter, r *http.Request, service *notifications.Service, actor repository.Principal, target notifications.Target) {
	var sub notifications.Subscription
	var err error
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		sub, err = service.GetSubscription(r.Context(), actor, target)
	case http.MethodPut:
		var change notifications.Change
		if !decodeJSON(w, r, &change) {
			return
		}
		sub, err = service.SetSubscription(r.Context(), actor, target, change)
	case http.MethodDelete:
		mode := notifications.ModeParticipating
		_, err = service.SetSubscription(r.Context(), actor, target, notifications.Change{Mode: &mode})
		if err == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if err != nil {
		writeNotificationError(w, err)
		return
	}
	writeNotificationJSON(w, sub)
}

func writeNotificationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, notifications.ErrNotFound):
		writeAPINotFound(w)
	case errors.Is(err, notifications.ErrSignInRequired):
		writeError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, notifications.ErrInvalidChange):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		writeDomainError(w, err)
	}
}

func writeNotificationJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if encoded, err := EncodeJSON(body); err == nil {
		_, _ = w.Write(encoded)
	}
}
