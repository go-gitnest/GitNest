package api

import (
	"net/http"
	"strings"

	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type teamResponse struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Slug         string `json:"slug"`
	Description  string `json:"description"`
	Visibility   string `json:"privacy"`
	ParentTeamID string `json:"parent_team_id,omitempty"`
	IsOwners     bool   `json:"is_owners"`
}

func newTeamResponse(team organizations.Team) teamResponse {
	return teamResponse{ID: team.ID, Name: team.Name, Slug: team.Slug, Description: team.Description, Visibility: string(team.Visibility), ParentTeamID: team.ParentTeamID, IsOwners: team.IsOwners}
}

// registerOrganizationTeams exposes the team and outside-collaborator API. The
// handlers only resolve identities and marshal values. Authorization remains in
// organizations.Service, including the 404 shape for secret teams.
func registerOrganizationTeams(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup, orgs OrganizationService, repos OrganizationRepositoryService, teams OrganizationTeamsService) {
	mux.HandleFunc("GET /api/v1/orgs/{org}/teams", func(w http.ResponseWriter, r *http.Request) {
		org, err := orgs.Get(r.Context(), principalFor(viewer(r, accounts)), r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		found, err := teams.ListTeams(r.Context(), principalFor(viewer(r, accounts)), org.ID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		out := make([]teamResponse, 0, len(found))
		for _, team := range found {
			out = append(out, newTeamResponse(team))
		}
		writeAPIJSON(w, http.StatusOK, false, out)
	})

	mux.HandleFunc("POST /api/v1/orgs/{org}/teams", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		org, err := orgs.Get(r.Context(), principalFor(user), r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		var body struct {
			Name         string `json:"name"`
			Description  string `json:"description"`
			Visibility   string `json:"privacy"`
			ParentTeamID string `json:"parent_team_id"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		team, err := teams.CreateTeam(r.Context(), organizations.TeamCreateInput{Actor: principalFor(user), OrganizationID: org.ID, Name: body.Name, Description: body.Description, Visibility: organizations.TeamVisibility(body.Visibility), ParentTeamID: body.ParentTeamID, Request: requestContextFor(r)})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeAPIJSON(w, http.StatusCreated, false, newTeamResponse(team))
	})

	mux.HandleFunc("GET /api/v1/orgs/{org}/teams/{team}", func(w http.ResponseWriter, r *http.Request) {
		org, orgErr := orgs.Get(r.Context(), principalFor(viewer(r, accounts)), r.PathValue("org"))
		if orgErr != nil {
			writeDomainError(w, orgErr)
			return
		}
		team, err := teams.GetTeam(r.Context(), principalFor(viewer(r, accounts)), org.ID, r.PathValue("team"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeAPIJSON(w, http.StatusOK, false, newTeamResponse(team))
	})
	mux.HandleFunc("GET /api/v1/orgs/{org}/teams/{team}/members", func(w http.ResponseWriter, r *http.Request) {
		org, err := orgs.Get(r.Context(), principalFor(viewer(r, accounts)), r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		team, err := teams.GetTeam(r.Context(), principalFor(viewer(r, accounts)), org.ID, r.PathValue("team"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		members, err := teams.ListTeamMembers(r.Context(), principalFor(viewer(r, accounts)), team.ID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		out := make([]map[string]string, 0, len(members))
		for _, member := range members {
			out = append(out, map[string]string{"user_id": member.UserID, "login": member.Username, "role": string(member.Role)})
		}
		writeAPIJSON(w, http.StatusOK, false, out)
	})

	mux.HandleFunc("PATCH /api/v1/orgs/{org}/teams/{team}", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		org, orgErr := orgs.Get(r.Context(), principalFor(user), r.PathValue("org"))
		if orgErr != nil {
			writeDomainError(w, orgErr)
			return
		}
		team, err := teams.GetTeam(r.Context(), principalFor(user), org.ID, r.PathValue("team"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		var body struct {
			Name         *string `json:"name"`
			Description  *string `json:"description"`
			Visibility   *string `json:"privacy"`
			ParentTeamID *string `json:"parent_team_id"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		var visibility *organizations.TeamVisibility
		if body.Visibility != nil {
			value := organizations.TeamVisibility(*body.Visibility)
			visibility = &value
		}
		updated, err := teams.UpdateTeam(r.Context(), organizations.TeamUpdateInput{Actor: principalFor(user), TeamID: team.ID, Name: body.Name, Description: body.Description, Visibility: visibility, Request: requestContextFor(r)})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if body.ParentTeamID != nil {
			if err = teams.SetTeamParent(r.Context(), organizations.TeamParentInput{Actor: principalFor(user), TeamID: team.ID, ParentTeamID: *body.ParentTeamID, Request: requestContextFor(r)}); err != nil {
				writeDomainError(w, err)
				return
			}
			updated, err = teams.GetTeam(r.Context(), principalFor(user), team.OrganizationID, updated.Slug)
			if err != nil {
				writeDomainError(w, err)
				return
			}
		}
		writeAPIJSON(w, http.StatusOK, false, newTeamResponse(updated))
	})

	mux.HandleFunc("DELETE /api/v1/orgs/{org}/teams/{team}", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		org, orgErr := orgs.Get(r.Context(), principalFor(user), r.PathValue("org"))
		if orgErr != nil {
			writeDomainError(w, orgErr)
			return
		}
		team, err := teams.GetTeam(r.Context(), principalFor(user), org.ID, r.PathValue("team"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if err = teams.DeleteTeam(r.Context(), principalFor(user), team.ID, requestContextFor(r)); err != nil {
			writeDomainError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("PUT /api/v1/orgs/{org}/teams/{team}/members/{username}", func(w http.ResponseWriter, r *http.Request) {
		mutateTeamMember(w, r, accounts, owners, orgs, teams, false)
	})
	mux.HandleFunc("PATCH /api/v1/orgs/{org}/teams/{team}/members/{username}", func(w http.ResponseWriter, r *http.Request) {
		mutateTeamMember(w, r, accounts, owners, orgs, teams, true)
	})
	mux.HandleFunc("DELETE /api/v1/orgs/{org}/teams/{team}/members/{username}", func(w http.ResponseWriter, r *http.Request) {
		mutateTeamMember(w, r, accounts, owners, orgs, teams, false, true)
	})

	mux.HandleFunc("PUT /api/v1/orgs/{org}/teams/{team}/repos/{repo}", func(w http.ResponseWriter, r *http.Request) {
		mutateTeamRepository(w, r, accounts, orgs, repos, teams, true)
	})
	mux.HandleFunc("DELETE /api/v1/orgs/{org}/teams/{team}/repos/{repo}", func(w http.ResponseWriter, r *http.Request) {
		mutateTeamRepository(w, r, accounts, orgs, repos, teams, false)
	})
	// GitHub-compatible clients include the owner segment on this route. The
	// service still resolves the repository inside the organization namespace.
	mux.HandleFunc("PUT /api/v1/orgs/{org}/teams/{team}/repos/{owner}/{repo}", func(w http.ResponseWriter, r *http.Request) {
		mutateTeamRepository(w, r, accounts, orgs, repos, teams, true)
	})
	mux.HandleFunc("DELETE /api/v1/orgs/{org}/teams/{team}/repos/{owner}/{repo}", func(w http.ResponseWriter, r *http.Request) {
		mutateTeamRepository(w, r, accounts, orgs, repos, teams, false)
	})

	mux.HandleFunc("POST /api/v1/orgs/{org}/outside-collaborators", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		org, err := orgs.Get(r.Context(), principalFor(user), r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		var body struct {
			Username     string `json:"username"`
			UserID       string `json:"user_id"`
			RepositoryID string `json:"repository_id"`
			Repository   string `json:"repository"`
			Role         string `json:"role"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		userID := body.UserID
		if body.Username != "" {
			target, targetOK := resolveAccount(w, r, owners, body.Username)
			if !targetOK {
				return
			}
			userID = target.ID
		}
		repoID := body.RepositoryID
		if repoID == "" && body.Repository != "" {
			row, _, resolveErr := repos.ResolveOrganization(r.Context(), principalFor(user), org.ID, body.Repository)
			if resolveErr != nil {
				writeDomainError(w, resolveErr)
				return
			}
			repoID = row.ID
		}
		role, roleErr := parseRole(body.Role)
		if roleErr != nil {
			writeDomainError(w, organizations.ErrInvalidTeamGrant)
			return
		}
		invitation, token, err := teams.InviteOutsideCollaborator(r.Context(), organizations.OutsideInvitationInput{Actor: principalFor(user), OrganizationID: org.ID, RepositoryID: repoID, UserID: userID, Role: role, Request: requestContextFor(r)})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeAPIJSON(w, http.StatusCreated, false, map[string]any{"id": invitation.ID, "repository_id": invitation.RepositoryID, "user_id": invitation.UserID, "role": role.String(), "token": token, "expires_at": invitation.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z")})
	})

	mux.HandleFunc("POST /api/v1/orgs/{org}/outside-collaborators/accept", func(w http.ResponseWriter, r *http.Request) {
		user, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		org, err := orgs.Get(r.Context(), principalFor(user), r.PathValue("org"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
		var body struct {
			Token string `json:"token"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		if body.Token == "" {
			body.Token = r.Header.Get("X-Outside-Collaborator-Token")
		}
		err = teams.AcceptOutsideCollaborator(r.Context(), organizations.AcceptOutsideInvitationInput{Actor: principalFor(user), OrganizationID: org.ID, Token: body.Token, Request: requestContextFor(r)})
		if err != nil {
			writeDomainError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func mutateTeamMember(w http.ResponseWriter, r *http.Request, accounts AccountService, owners RepositoryOwnerLookup, orgs OrganizationService, teams OrganizationTeamsService, roleBody bool, remove ...bool) {
	user, digest, ok := requireSession(w, r, accounts)
	if !ok || !requireCSRF(w, r, digest) {
		return
	}
	org, err := orgs.Get(r.Context(), principalFor(user), r.PathValue("org"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	team, err := teams.GetTeam(r.Context(), principalFor(user), org.ID, r.PathValue("team"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	target, ok := resolveAccount(w, r, owners, r.PathValue("username"))
	if !ok {
		return
	}
	if len(remove) > 0 && remove[0] {
		err = teams.RemoveTeamMember(r.Context(), organizations.TeamMemberInput{Actor: principalFor(user), TeamID: team.ID, UserID: target.ID, Request: requestContextFor(r)})
	} else {
		role := organizations.TeamRoleMember
		if roleBody {
			var body struct {
				Role string `json:"role"`
			}
			if !decodeJSON(w, r, &body) {
				return
			}
			role = organizations.TeamRole(strings.ToLower(strings.TrimSpace(body.Role)))
		}
		input := organizations.TeamMemberInput{Actor: principalFor(user), TeamID: team.ID, UserID: target.ID, Role: role, Request: requestContextFor(r)}
		if roleBody {
			err = teams.ChangeTeamMemberRole(r.Context(), input)
		} else {
			err = teams.AddTeamMember(r.Context(), input)
		}
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func mutateTeamRepository(w http.ResponseWriter, r *http.Request, accounts AccountService, orgs OrganizationService, repos OrganizationRepositoryService, teams OrganizationTeamsService, grant bool) {
	user, digest, ok := requireSession(w, r, accounts)
	if !ok || !requireCSRF(w, r, digest) {
		return
	}
	org, err := orgs.Get(r.Context(), principalFor(user), r.PathValue("org"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	team, err := teams.GetTeam(r.Context(), principalFor(user), org.ID, r.PathValue("team"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	row, _, err := repos.ResolveOrganization(r.Context(), principalFor(user), org.ID, r.PathValue("repo"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	role := repository.LevelRead
	if grant {
		var body struct {
			Role string `json:"role"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		role, err = parseRole(body.Role)
		if err != nil {
			writeDomainError(w, organizations.ErrInvalidTeamGrant)
			return
		}
		err = teams.GrantTeamRepository(r.Context(), organizations.TeamRepositoryInput{Actor: principalFor(user), TeamID: team.ID, RepositoryID: row.ID, Role: role, Request: requestContextFor(r)})
	} else {
		err = teams.RevokeTeamRepository(r.Context(), organizations.TeamRepositoryInput{Actor: principalFor(user), TeamID: team.ID, RepositoryID: row.ID, Request: requestContextFor(r)})
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
