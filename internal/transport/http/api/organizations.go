package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type OrganizationService interface {
	Create(context.Context, organizations.CreateInput) (organizations.Organization, error)
	Get(context.Context, repository.Principal, string) (organizations.Organization, error)
	UpdateProfile(context.Context, organizations.ProfileInput) (organizations.Organization, error)
	ListMembers(context.Context, organizations.MemberListInput) ([]organizations.Member, error)
	AddMember(context.Context, organizations.MemberInput) error
	ChangeRole(context.Context, organizations.MemberInput) error
	RemoveMember(context.Context, organizations.MemberInput) error
}

// OrganizationTeamsService is the optional collaboration half of the
// organization service. Keeping it separate preserves the W2.10 transport
// seam for lightweight fakes while the team migration is introduced.
type OrganizationTeamsService interface {
	CreateTeam(context.Context, organizations.TeamCreateInput) (organizations.Team, error)
	GetTeam(context.Context, repository.Principal, string, string) (organizations.Team, error)
	ListTeams(context.Context, repository.Principal, string) ([]organizations.Team, error)
	UpdateTeam(context.Context, organizations.TeamUpdateInput) (organizations.Team, error)
	DeleteTeam(context.Context, repository.Principal, string, audit.RequestContext) error
	AddTeamMember(context.Context, organizations.TeamMemberInput) error
	ListTeamMembers(context.Context, repository.Principal, string) ([]organizations.TeamMember, error)
	ChangeTeamMemberRole(context.Context, organizations.TeamMemberInput) error
	RemoveTeamMember(context.Context, organizations.TeamMemberInput) error
	SetTeamParent(context.Context, organizations.TeamParentInput) error
	GrantTeamRepository(context.Context, organizations.TeamRepositoryInput) error
	RevokeTeamRepository(context.Context, organizations.TeamRepositoryInput) error
	InviteOutsideCollaborator(context.Context, organizations.OutsideInvitationInput) (organizations.OutsideInvitation, string, error)
	AcceptOutsideCollaborator(context.Context, organizations.AcceptOutsideInvitationInput) error
}

type OrganizationRepositoryService interface {
	Create(context.Context, repository.CreateInput) (repository.Repository, error)
	ResolveOrganization(context.Context, repository.Principal, string, string) (repository.Repository, repository.Level, error)
	List(context.Context, repository.ListQuery) (repository.Page, error)
}

type organizationResponse struct {
	Login     string `json:"login"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatar_url"`
	Bio       string `json:"bio"`
	Location  string `json:"location"`
	Website   string `json:"website"`
}
type organizationMemberResponse struct {
	Login string `json:"login"`
	Role  string `json:"role"`
}

func newOrganizationResponse(o organizations.Organization) organizationResponse {
	return organizationResponse{Login: o.Login, Name: o.DisplayName, AvatarURL: o.AvatarURL, Bio: o.Bio, Location: o.Location, Website: o.Website}
}

// RegisterOrganizations adds organization profile, membership, and repository routes.
func RegisterOrganizations(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup, service OrganizationService, repos OrganizationRepositoryService) {
	mux.HandleFunc("POST /api/v1/orgs", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		var body struct {
			Login     string `json:"login"`
			Name      string `json:"name"`
			AvatarURL string `json:"avatar_url"`
			Bio       string `json:"bio"`
			Location  string `json:"location"`
			Website   string `json:"website"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		org, err := service.Create(r.Context(), organizations.CreateInput{Actor: principalFor(user), Login: body.Login, DisplayName: body.Name, AvatarURL: body.AvatarURL, Bio: body.Bio, Location: body.Location, Website: body.Website, Request: requestContextFor(r)})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeAPIJSON(w, http.StatusCreated, false, newOrganizationResponse(org))
	})

	mux.HandleFunc("GET /api/v1/orgs/{org}", func(w http.ResponseWriter, r *http.Request) {
		org, err := service.Get(r.Context(), principalFor(viewer(r, accounts)), r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeAPIJSON(w, http.StatusOK, true, newOrganizationResponse(org))
	})
	mux.HandleFunc("PATCH /api/v1/orgs/{org}", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		org, err := service.Get(r.Context(), principalFor(user), r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		var body struct {
			Name      *string `json:"name"`
			AvatarURL *string `json:"avatar_url"`
			Bio       *string `json:"bio"`
			Location  *string `json:"location"`
			Website   *string `json:"website"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		updated, err := service.UpdateProfile(r.Context(), organizations.ProfileInput{Actor: principalFor(user), OrganizationID: org.ID, DisplayName: body.Name, AvatarURL: body.AvatarURL, Bio: body.Bio, Location: body.Location, Website: body.Website, Request: requestContextFor(r)})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeAPIJSON(w, http.StatusOK, false, newOrganizationResponse(updated))
	})
	mux.HandleFunc("GET /api/v1/orgs/{org}/members", func(w http.ResponseWriter, r *http.Request) {
		principal, ok := resourcePrincipal(w, r, accounts)
		if !ok {
			return
		}
		org, err := service.Get(r.Context(), principal, r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		members, err := service.ListMembers(r.Context(), organizations.MemberListInput{Actor: principal, OrganizationID: org.ID, Search: r.URL.Query().Get("query")})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		out := make([]organizationMemberResponse, 0, len(members))
		for _, m := range members {
			out = append(out, organizationMemberResponse{Login: m.Username, Role: string(m.Role)})
		}
		writeAPIJSON(w, http.StatusOK, false, out)
	})

	mux.HandleFunc("PUT /api/v1/orgs/{org}/memberships/{username}", func(w http.ResponseWriter, r *http.Request) {
		mutateOrganizationMember(w, r, accounts, owners, service, organizations.RoleMember)
	})
	mux.HandleFunc("PATCH /api/v1/orgs/{org}/memberships/{username}", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Role string `json:"role"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		role := organizations.Role(body.Role)
		mutateOrganizationMemberRole(w, r, accounts, owners, service, role)
	})
	mux.HandleFunc("DELETE /api/v1/orgs/{org}/memberships/{username}", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		org, err := service.Get(r.Context(), principalFor(user), r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		target, ok := resolveAccount(w, r, owners, r.PathValue("username"))
		if !ok {
			return
		}
		err = service.RemoveMember(r.Context(), organizations.MemberInput{Actor: principalFor(user), OrganizationID: org.ID, UserID: target.ID, Request: requestContextFor(r)})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /api/v1/orgs/{org}/repos", func(w http.ResponseWriter, r *http.Request) {
		org, err := service.Get(r.Context(), principalFor(viewer(r, accounts)), r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		p, err := parsePagination(r)
		if err != nil {
			writeValidationError(w, err)
			return
		}
		viewerUser := viewer(r, accounts)
		visibility := repository.Visibility(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("visibility"))))
		query := strings.TrimSpace(r.URL.Query().Get("q"))
		if query != "" {
			query = repository.FoldName(query) + "%"
		}
		page, err := repos.List(r.Context(), repository.ListQuery{Viewer: principalFor(viewerUser), OrganizationID: org.ID, Visibility: visibility, NameQuery: query, Limit: p.perPage, Offset: p.offset()})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		out := make([]repositoryResponse, 0, len(page.Repositories))
		for _, row := range page.Repositories {
			_, level, e := repos.ResolveOrganization(r.Context(), principalFor(viewerUser), org.ID, row.Name)
			if e != nil {
				writeDomainError(w, e)
				return
			}
			out = append(out, newRepositoryResponse(row, org.Login, level))
		}
		writeAPIJSON(w, http.StatusOK, false, out)
	})
	mux.HandleFunc("POST /api/v1/orgs/{org}/repos", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		org, err := service.Get(r.Context(), principalFor(user), r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		var body struct {
			Name, Description, Visibility string
			TemplateOwner                 string `json:"template_owner"`
			TemplateRepo                  string `json:"template_repo"`
			Template                      string `json:"template"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		templateID, err := resolveTemplateID(r, owners, repos, principalFor(user), body.TemplateOwner, body.TemplateRepo, body.Template)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		created, err := repos.Create(r.Context(), repository.CreateInput{Actor: principalFor(user), OwnerID: user.ID, OrganizationID: org.ID, Name: body.Name, Description: body.Description, Visibility: repository.Visibility(body.Visibility), TemplateRepositoryID: templateID, Request: requestContextFor(r)})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeAPIJSON(w, http.StatusCreated, false, newRepositoryResponse(created, org.Login, repository.LevelOwner))
	})
	if teams, ok := service.(OrganizationTeamsService); ok {
		registerOrganizationTeams(mux, accounts, owners, service, repos, teams)
	}
}

func mutateOrganizationMember(w http.ResponseWriter, r *http.Request, accounts AccountService, owners RepositoryOwnerLookup, service OrganizationService, role organizations.Role) {
	user, digest, ok := requireSession(w, r, accounts)
	if !ok || !requireCSRF(w, r, digest) {
		return
	}
	org, err := service.Get(r.Context(), principalFor(user), r.PathValue("org"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	target, ok := resolveAccount(w, r, owners, r.PathValue("username"))
	if !ok {
		return
	}
	err = service.AddMember(r.Context(), organizations.MemberInput{Actor: principalFor(user), OrganizationID: org.ID, UserID: target.ID, Role: role, Request: requestContextFor(r)})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func mutateOrganizationMemberRole(w http.ResponseWriter, r *http.Request, accounts AccountService, owners RepositoryOwnerLookup, service OrganizationService, role organizations.Role) {
	user, digest, ok := requireSession(w, r, accounts)
	if !ok || !requireCSRF(w, r, digest) {
		return
	}
	org, err := service.Get(r.Context(), principalFor(user), r.PathValue("org"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	target, ok := resolveAccount(w, r, owners, r.PathValue("username"))
	if !ok {
		return
	}
	err = service.ChangeRole(r.Context(), organizations.MemberInput{Actor: principalFor(user), OrganizationID: org.ID, UserID: target.ID, Role: role, Request: requestContextFor(r)})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
