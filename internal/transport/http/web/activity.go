package web

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/go-gitnest/GitNest/internal/activity"
	"github.com/go-gitnest/GitNest/internal/i18n"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// ActivityReadService is the shared activity application service.
type ActivityReadService interface {
	RepositoryEvents(context.Context, repository.Principal, string, int, int) (activity.Page, error)
	OrganizationEvents(context.Context, repository.Principal, string, int, int) (activity.Page, error)
}

// ForkReadService is the repository service's visibility-filtered fork list.
type ForkReadService interface {
	ListForks(context.Context, repository.Principal, string, int, int) (repository.ForkPage, error)
}

type activityEventView struct {
	Type      string
	Actor     string
	ActorKind string
	At        string
}

type repositoryEventsPage struct {
	*resolved
	Events    []activityEventView
	MoreHref  string
	OlderHref string
}

type organizationEventsPage struct {
	*page
	Organization organizations.Organization
	FullName     string
	Events       []activityEventView
	MoreHref     string
	OlderHref    string
}

type forkView struct {
	Name       string
	Owner      string
	Href       string
	Visibility string
}

type forksPage struct {
	*resolved
	Forks    []forkView
	MoreHref string
}

func (h *Handler) WithActivity(service ActivityReadService) *Handler {
	h.activity = service
	return h
}

func (h *Handler) WithForks(service ForkReadService) *Handler {
	h.forks = service
	return h
}

func (h *Handler) repositoryEvents(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	view, ok := c.resolve(repository.LevelRead)
	if !ok {
		return
	}
	pageNum, size, err := activityPageParams(r)
	if err != nil {
		c.notFound()
		return
	}
	found, err := h.activity.RepositoryEvents(r.Context(), c.viewer(), view.row.ID, size, (pageNum-1)*size)
	if err != nil {
		c.notFound()
		return
	}
	data := &repositoryEventsPage{resolved: view, Events: activityViews(found.Events)}
	if pageNum > 1 {
		data.OlderHref = eventsPageHref(r, pageNum-1, size)
	}
	if found.HasMore {
		data.MoreHref = eventsPageHref(r, pageNum+1, size)
	}
	c.render("events.html", data)
}

func (h *Handler) organizationEvents(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	org, err := h.organizations.Get(r.Context(), c.viewer(), r.PathValue("org"))
	if err != nil {
		c.notFound()
		return
	}
	pageNum, size, err := activityPageParams(r)
	if err != nil {
		c.notFound()
		return
	}
	found, err := h.activity.OrganizationEvents(r.Context(), c.viewer(), org.ID, size, (pageNum-1)*size)
	if err != nil {
		c.notFound()
		return
	}
	data := &organizationEventsPage{
		page:         &page{Title: c.catalogue().T(i18n.IDActivityHeading, org.DisplayName), Locale: c.catalogue().Locale(), NoIndex: true, StyleSheets: h.static.versioned()},
		Organization: org, Events: activityViews(found.Events),
	}
	if pageNum > 1 {
		data.OlderHref = eventsPageHref(r, pageNum-1, size)
	}
	if found.HasMore {
		data.MoreHref = eventsPageHref(r, pageNum+1, size)
	}
	c.render("events.html", data)
}

func (h *Handler) forkList(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	view, ok := c.resolve(repository.LevelRead)
	if !ok {
		return
	}
	pageNum, size, err := activityPageParams(r)
	if err != nil {
		c.notFound()
		return
	}
	found, err := h.forks.ListForks(r.Context(), c.viewer(), view.row.ID, size, (pageNum-1)*size)
	if err != nil {
		c.notFound()
		return
	}
	data := &forksPage{resolved: view}
	for _, fork := range found.Forks {
		data.Forks = append(data.Forks, forkView{
			Name: fork.Repository.Name, Owner: fork.Owner,
			Href:       h.basePath + "/" + fork.Owner + "/" + fork.Repository.Name,
			Visibility: string(fork.Repository.Visibility),
		})
	}
	if found.HasMore {
		data.MoreHref = forksPageHref(r, pageNum+1, size)
	}
	c.render("forks.html", data)
}

func activityViews(events []activity.Event) []activityEventView {
	views := make([]activityEventView, 0, len(events))
	for _, event := range events {
		views = append(views, activityEventView{Type: event.Type, Actor: event.Actor, ActorKind: string(event.ActorKind), At: formatPageTime(event.CreatedAt)})
	}
	return views
}

func activityPageParams(r *http.Request) (int, int, error) {
	page, err := parsePage(r)
	if err != nil {
		return 0, 0, err
	}
	size := activity.DefaultPageSize
	if raw := r.URL.Query().Get("per_page"); raw != "" {
		size, err = strconv.Atoi(raw)
		if err != nil || size < 1 {
			return 0, 0, errors.New("per_page must be positive")
		}
		if size > activity.MaxPageSize {
			size = activity.MaxPageSize
		}
	}
	return page, size, nil
}

func eventsPageHref(r *http.Request, page, size int) string {
	base := r.URL.Path + "?page=" + strconv.Itoa(page)
	if size != activity.DefaultPageSize {
		base += "&per_page=" + strconv.Itoa(size)
	}
	return base
}

func forksPageHref(r *http.Request, page, size int) string {
	return eventsPageHref(r, page, size)
}
