package api

import (
	"errors"
	"math"
	"net/http"

	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/permission"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/go-gitnest/GitNest/internal/webhooks"
)

type hookConfigRequest struct {
	URL         *string `json:"url"`
	ContentType *string `json:"content_type"`
	Secret      string  `json:"secret"`
	LegacySHA1  *bool   `json:"legacy_sha1"`
}

type hookRequest struct {
	Name   string            `json:"name"`
	Events *[]string         `json:"events"`
	Active *bool             `json:"active"`
	Config hookConfigRequest `json:"config"`
}

type webhookConfigResponse struct {
	URL         string `json:"url"`
	ContentType string `json:"content_type"`
	LegacySHA1  bool   `json:"legacy_sha1"`
}

type webhookResponse struct {
	ID        string                `json:"id"`
	Name      string                `json:"name"`
	Active    bool                  `json:"active"`
	Events    []string              `json:"events"`
	Config    webhookConfigResponse `json:"config"`
	CreatedAt APITimestamp          `json:"created_at"`
	UpdatedAt APITimestamp          `json:"updated_at"`
}

type createdWebhookResponse struct {
	webhookResponse
	Secret string `json:"secret,omitempty"`
}

type webhookAttemptResponse struct {
	ID             string            `json:"id"`
	GUID           string            `json:"guid"`
	HookID         string            `json:"hook_id"`
	Event          string            `json:"event"`
	EventVersion   int               `json:"event_version"`
	Status         string            `json:"status"`
	Attempt        int               `json:"attempt"`
	RequestHeaders map[string]string `json:"request_headers"`
	BodyDigest     string            `json:"body_digest"`
	BodySize       int               `json:"body_size"`
	StatusCode     *int              `json:"status_code"`
	Response       string            `json:"response_body_prefix"`
	Error          string            `json:"error"`
	DurationMS     *int64            `json:"duration_ms"`
	CreatedAt      APITimestamp      `json:"created_at"`
	FinishedAt     *APITimestamp     `json:"finished_at"`
	NextAttemptAt  *APITimestamp     `json:"next_attempt_at"`
}

func newWebhookResponse(sub webhooks.Subscription) webhookResponse {
	return webhookResponse{ID: sub.ID, Name: "web", Active: sub.Active, Events: sub.Events,
		Config:    webhookConfigResponse{URL: sub.TargetURL, ContentType: sub.ContentType, LegacySHA1: sub.LegacySHA1},
		CreatedAt: NewAPITimestamp(sub.CreatedAt), UpdatedAt: NewAPITimestamp(sub.UpdatedAt)}
}

func newWebhookAttempt(row webhooks.Attempt) webhookAttemptResponse {
	view := webhookAttemptResponse{ID: row.DeliveryID, GUID: row.DeliveryID, HookID: row.SubscriptionID, Event: row.EventName,
		EventVersion: row.EventVersion, Status: row.State, Attempt: row.Number, RequestHeaders: row.Headers,
		BodyDigest: row.BodyDigest, BodySize: row.BodySize, StatusCode: row.ResponseStatus, Response: row.ResponsePrefix,
		Error: row.Error, DurationMS: row.DurationMS, CreatedAt: NewAPITimestamp(row.CreatedAt)}
	if row.FinishedAt != nil {
		finished := NewAPITimestamp(*row.FinishedAt)
		view.FinishedAt = &finished
	}
	if row.State == "pending" {
		next := NewAPITimestamp(row.NextAttemptAt)
		view.NextAttemptAt = &next
	}
	return view
}

type hookTarget func(http.ResponseWriter, *http.Request) (webhooks.Actor, webhooks.Scope, bool)

func RegisterWebhooks(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup, repos RepositoryService, orgs *organizations.Service, apps *identity.AppService, hooks *webhooks.Service) {
	account := func(w http.ResponseWriter, r *http.Request) (webhooks.Actor, webhooks.Scope, bool) {
		user, digest, ok := requireSession(w, r, accounts)
		if !ok || (r.Method != http.MethodGet && !requireCSRF(w, r, digest)) {
			return webhooks.Actor{}, webhooks.Scope{}, false
		}
		return webhooks.Actor{Principal: principalFor(user)}, webhooks.Scope{}, true
	}
	repoTarget := func(w http.ResponseWriter, r *http.Request) (webhooks.Actor, webhooks.Scope, bool) {
		actor, _, ok := account(w, r)
		if !ok {
			return actor, webhooks.Scope{}, false
		}
		repo, _, _, ok := resolveRepositoryFor(w, r, owners, repos, actor.Principal, repository.LevelRead, permission.Administration)
		return actor, webhooks.Scope{RepositoryID: repo.ID}, ok
	}
	orgTarget := func(w http.ResponseWriter, r *http.Request) (webhooks.Actor, webhooks.Scope, bool) {
		actor, _, ok := account(w, r)
		if !ok {
			return actor, webhooks.Scope{}, false
		}
		org, err := orgs.Get(r.Context(), actor.Principal, r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return actor, webhooks.Scope{}, false
		}
		return actor, webhooks.Scope{OrganizationID: org.ID}, true
	}
	appTarget := func(w http.ResponseWriter, r *http.Request) (webhooks.Actor, webhooks.Scope, bool) {
		app, ok := requireAppJWT(w, r, apps)
		return webhooks.Actor{App: app}, webhooks.Scope{AppID: app.InternalID()}, ok
	}
	registerHookScope(mux, "/api/v1/repos/{owner}/{repo}/hooks", repoTarget, hooks, true)
	registerHookScope(mux, "/api/v1/orgs/{org}/hooks", orgTarget, hooks, true)
	registerHookScope(mux, "/api/v1/app/hooks", appTarget, hooks, true)
	registerHookScope(mux, "/api/v1/hooks", account, hooks, false)
}

func registerHookScope(mux *http.ServeMux, base string, resolve hookTarget, hooks *webhooks.Service, collection bool) {
	register := func(method, path string, action func(http.ResponseWriter, *http.Request, webhooks.Actor, webhooks.Scope)) {
		mux.HandleFunc(method+" "+base+path, func(w http.ResponseWriter, r *http.Request) {
			actor, scope, ok := resolve(w, r)
			if ok {
				action(w, r, actor, scope)
			}
		})
	}
	if collection {
		register(http.MethodPost, "", func(w http.ResponseWriter, r *http.Request, actor webhooks.Actor, scope webhooks.Scope) {
			var input hookRequest
			if !decodeJSON(w, r, &input) {
				return
			}
			if input.Name != "" && input.Name != "web" {
				WriteValidationError(w, "hook", "name", "invalid", "webhook name must be web")
				return
			}
			created, err := hooks.Create(r.Context(), actor, scope, hookConfiguration(input), input.Config.Secret, requestContextFor(r))
			if err != nil {
				writeWebhookError(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, createdWebhookResponse{webhookResponse: newWebhookResponse(created.Subscription), Secret: created.Secret})
		})
		register(http.MethodGet, "", func(w http.ResponseWriter, r *http.Request, actor webhooks.Actor, scope webhooks.Scope) {
			page, offset, ok := hookPage(w, r)
			if !ok {
				return
			}
			rows, total, err := hooks.List(r.Context(), actor, scope, page.PerPage, offset)
			if err != nil {
				writeWebhookError(w, err)
				return
			}
			result := make([]webhookResponse, 0, len(rows))
			for _, row := range rows {
				result = append(result, newWebhookResponse(row))
			}
			SetPaginationHeaders(w, r, page, total)
			writeJSON(w, http.StatusOK, result)
		})
	}
	register(http.MethodGet, "/{hook}", func(w http.ResponseWriter, r *http.Request, actor webhooks.Actor, scope webhooks.Scope) {
		row, err := hooks.Get(r.Context(), actor, scope, r.PathValue("hook"))
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, newWebhookResponse(row))
	})
	register(http.MethodPatch, "/{hook}", func(w http.ResponseWriter, r *http.Request, actor webhooks.Actor, scope webhooks.Scope) {
		var input hookRequest
		if !decodeJSON(w, r, &input) {
			return
		}
		if input.Config.Secret != "" {
			WriteValidationError(w, "hook", "secret", "invalid", "set a signing secret when creating a webhook")
			return
		}
		row, err := hooks.Update(r.Context(), actor, scope, r.PathValue("hook"), hookConfiguration(input), requestContextFor(r))
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, newWebhookResponse(row))
	})
	register(http.MethodDelete, "/{hook}", func(w http.ResponseWriter, r *http.Request, actor webhooks.Actor, scope webhooks.Scope) {
		if err := hooks.Delete(r.Context(), actor, scope, r.PathValue("hook"), requestContextFor(r)); err != nil {
			writeWebhookError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	deliveries := func(w http.ResponseWriter, r *http.Request, actor webhooks.Actor, scope webhooks.Scope) {
		page, offset, ok := hookPage(w, r)
		if !ok {
			return
		}
		deliveryID := r.PathValue("delivery")
		if deliveryID != "" {
			// The detail endpoint returns the latest attempt, consistent with
			// the list which shows every attempt and its shared delivery GUID.
			page.PerPage, offset = 1, 0
		}
		rows, total, err := hooks.ListDeliveries(r.Context(), actor, scope, r.PathValue("hook"), deliveryID,
			r.URL.Query().Get("status"), page.PerPage, offset)
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		if deliveryID != "" {
			writeJSON(w, http.StatusOK, newWebhookAttempt(rows[0]))
			return
		}
		result := make([]webhookAttemptResponse, 0, len(rows))
		for _, row := range rows {
			result = append(result, newWebhookAttempt(row))
		}
		SetPaginationHeaders(w, r, page, total)
		writeJSON(w, http.StatusOK, result)
	}
	register(http.MethodGet, "/{hook}/deliveries", deliveries)
	register(http.MethodGet, "/{hook}/deliveries/{delivery}", deliveries)
	redeliver := func(w http.ResponseWriter, r *http.Request, actor webhooks.Actor, scope webhooks.Scope) {
		count, err := hooks.Redeliver(r.Context(), actor, scope, r.PathValue("hook"), r.PathValue("delivery"), requestContextFor(r))
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, struct {
			Queued int `json:"queued"`
		}{count})
	}
	register(http.MethodPost, "/{hook}/deliveries/{delivery}/attempts", redeliver)
	register(http.MethodPost, "/{hook}/deliveries/redeliver-failed", redeliver)
}

func hookConfiguration(input hookRequest) webhooks.Configuration {
	return webhooks.Configuration{URL: input.Config.URL, ContentType: input.Config.ContentType,
		LegacySHA1: input.Config.LegacySHA1, Events: input.Events, Active: input.Active}
}

func hookPage(w http.ResponseWriter, r *http.Request) (PageOptions, int, bool) {
	page, err := ParsePageOptions(r.URL.Query())
	if err != nil {
		WriteValidationError(w, "hook", "page", "invalid", err.Error())
		return PageOptions{}, 0, false
	}
	if page.Page-1 > math.MaxInt/page.PerPage {
		return page, math.MaxInt, true
	}
	return page, (page.Page - 1) * page.PerPage, true
}

func writeWebhookError(w http.ResponseWriter, err error) {
	var validation webhooks.ValidationError
	switch {
	case errors.As(err, &validation):
		WriteValidationError(w, "hook", validation.Field, "invalid", validation.Message)
	case errors.Is(err, webhooks.ErrNotFound):
		writeAPINotFound(w)
	case errors.Is(err, webhooks.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeDomainError(w, err)
	}
}
