package api

import (
	"context"
	"net/http"

	"github.com/go-gitnest/GitNest/internal/activity"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// ActivityService is the shared feed service. Authorization lives there so the
// API and server-rendered pages cannot disagree about who may read a feed.
type ActivityService interface {
	RepositoryEvents(context.Context, repository.Principal, string, int, int) (activity.Page, error)
	OrganizationEvents(context.Context, repository.Principal, string, int, int) (activity.Page, error)
}

// RegisterActivity adds repository and organization event feeds.
func RegisterActivity(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup,
	repositories RepositoryService, orgs OrganizationService, service ActivityService) {
	mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/events", func(w http.ResponseWriter, r *http.Request) {
		row, _, level, ok := resolveRepository(w, r, accounts, owners, repositories, repository.LevelRead)
		if !ok {
			return
		}
		page, err := parsePagination(r)
		if err != nil {
			writeValidationError(w, err)
			return
		}
		found, err := service.RepositoryEvents(r.Context(), principalFor(viewer(r, accounts)), row.ID, page.perPage, page.offset())
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if link := linkHeader(r, page, found.HasMore); link != "" {
			w.Header().Set("Link", link)
		}
		items := make([]activity.Event, len(found.Events))
		copy(items, found.Events)
		public := row.Visibility == repository.VisibilityPublic && level == repository.LevelRead
		writeAPIJSON(w, http.StatusOK, public, items)
	})

	mux.HandleFunc("GET /api/v1/orgs/{org}/events", func(w http.ResponseWriter, r *http.Request) {
		org, err := orgs.Get(r.Context(), principalFor(viewer(r, accounts)), r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		page, err := parsePagination(r)
		if err != nil {
			writeValidationError(w, err)
			return
		}
		found, err := service.OrganizationEvents(r.Context(), principalFor(viewer(r, accounts)), org.ID, page.perPage, page.offset())
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if link := linkHeader(r, page, found.HasMore); link != "" {
			w.Header().Set("Link", link)
		}
		writeAPIJSON(w, http.StatusOK, false, found.Events)
	})
}
