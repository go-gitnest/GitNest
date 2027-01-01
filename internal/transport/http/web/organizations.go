package web

import (
	"context"
	"html/template"
	"net/http"
	"strings"

	"github.com/go-gitnest/GitNest/internal/i18n"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type OrganizationReadService interface {
	Get(context.Context, repository.Principal, string) (organizations.Organization, error)
	ListMembers(context.Context, organizations.MemberListInput) ([]organizations.Member, error)
}
type OrganizationRepositoryService interface {
	List(context.Context, repository.ListQuery) (repository.Page, error)
}

type organizationPage struct {
	*page
	Organization organizations.Organization
	Members      []organizations.Member
	Repositories []organizationRepoView
	Search       string
	Error        string
}
type organizationRepoView struct{ Name, Description, Visibility, Href string }

func (h *Handler) WithOrganizations(service OrganizationReadService, repos OrganizationRepositoryService) *Handler {
	h.organizations = service
	h.organizationRepos = repos
	return h
}

func (h *Handler) organizationProfile(w http.ResponseWriter, r *http.Request) {
	org, err := h.organizations.Get(r.Context(), requestContext{handler: h, writer: w, request: r}.viewer(), r.PathValue("org"))
	if err != nil {
		requestContext{handler: h, writer: w, request: r}.notFound()
		return
	}
	viewer := requestContext{handler: h, writer: w, request: r}.viewer()
	data := &organizationPage{page: &page{Title: org.DisplayName, Locale: catalogueForRequest(r).Locale(), StyleSheets: h.static.versioned()}, Organization: org}
	if h.organizationRepos != nil {
		found, listErr := h.organizationRepos.List(r.Context(), repository.ListQuery{Viewer: viewer, OrganizationID: org.ID, Limit: 100})
		if listErr == nil {
			for _, row := range found.Repositories {
				data.Repositories = append(data.Repositories, organizationRepoView{Name: row.Name, Description: row.Description, Visibility: string(row.Visibility), Href: "/" + org.Login + "/" + row.Name})
			}
		}
	}
	h.renderOrganization(w, r, data)
}

func (h *Handler) organizationMembers(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	org, err := h.organizations.Get(r.Context(), c.viewer(), r.PathValue("org"))
	if err != nil {
		c.notFound()
		return
	}
	members, err := h.organizations.ListMembers(r.Context(), organizations.MemberListInput{Actor: c.viewer(), OrganizationID: org.ID, Search: r.URL.Query().Get("query")})
	if err != nil {
		c.notFound()
		return
	}
	data := &organizationPage{page: &page{Title: c.catalogue().T(i18n.IDOrganizationPeopleTitle, org.DisplayName), Locale: c.catalogue().Locale(), StyleSheets: h.static.versioned()}, Organization: org, Members: members, Search: r.URL.Query().Get("query")}
	h.renderOrganization(w, r, data)
}

func (h *Handler) renderOrganization(w http.ResponseWriter, r *http.Request, data *organizationPage) {
	c := requestContext{handler: h, writer: w, request: r}
	c.render("organization.html", data)
}

func (h *Handler) organizationNew(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	form, ok := h.formFor(c)
	if !ok && c.authenticated() {
		c.unavailable()
		return
	}
	data := &organizationPage{page: &page{Title: c.catalogue().T(i18n.IDOrganizationCreateTitle), Locale: c.catalogue().Locale(), StyleSheets: h.static.versioned()}, Error: ""}
	data.Members = []organizations.Member{{Username: form.CSRF}}
	c.render("organization_new.html", data)
}

func (h *Handler) organizationCreate(w http.ResponseWriter, r *http.Request) {
	c := requestContext{handler: h, writer: w, request: r}
	if !h.requireFormSession(c) {
		return
	}
	if err := r.ParseForm(); err != nil {
		c.unavailable()
		return
	}
	user := c.user()
	org, err := h.organizations.(interface {
		Create(context.Context, organizations.CreateInput) (organizations.Organization, error)
	}).Create(r.Context(), organizations.CreateInput{Actor: repository.User(user.ID, user.IsAdmin), Login: strings.TrimSpace(r.FormValue("login")), DisplayName: r.FormValue("name"), Bio: r.FormValue("bio"), Location: r.FormValue("location"), Website: r.FormValue("website"), Request: formRequestContext(r)})
	if err != nil {
		c.renderError(http.StatusUnprocessableEntity, i18n.IDOrganizationCreateTitle, err.Error())
		return
	}
	http.Redirect(w, r, "/orgs/"+org.Login, http.StatusSeeOther)
}

// Keep the import of html/template tied to this surface's explicit safe field,
// should a future profile add sanitized Markdown.
var _ template.HTML
