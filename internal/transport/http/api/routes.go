package api

// RouteDescriptor is the versioned public route catalogue.  It is metadata
// only.  Registration remains in the neighbouring handler files so existing
// service wiring and authorization paths stay intact.
type RouteDescriptor struct {
	Method   string
	Path     string
	Resource string
}

// VersionedRouteTable names implemented routes and the response family they
// use.  Future resources have response schemas in rest_plumbing.go but are not
// listed here until their domain services exist.
var VersionedRouteTable = []RouteDescriptor{
	{Method: "GET", Path: "/api/v1/user", Resource: "user"},
	{Method: "POST", Path: "/api/v1/user/tokens", Resource: "access_token_metadata"},
	{Method: "GET", Path: "/api/v1/user/tokens", Resource: "access_token_metadata"},
	{Method: "DELETE", Path: "/api/v1/user/tokens/{token}", Resource: "access_token_metadata"},
	{Method: "POST", Path: "/api/v1/user/oauth-apps", Resource: "oauth_app"},
	{Method: "GET", Path: "/api/v1/user/authorized-apps", Resource: "oauth_authorization"},
	{Method: "DELETE", Path: "/api/v1/user/authorized-apps/{client_id}", Resource: "oauth_authorization"},
	{Method: "GET", Path: "/api/v1/orgs/{org}/oauth-authorizations", Resource: "oauth_authorization"},
	{Method: "POST", Path: "/api/v1/apps", Resource: "app"},
	{Method: "GET", Path: "/api/v1/apps/{app}", Resource: "app"},
	{Method: "POST", Path: "/api/v1/apps/{app}/installations", Resource: "installation"},
	{Method: "GET", Path: "/api/v1/app", Resource: "app"},
	{Method: "GET", Path: "/api/v1/app/installations", Resource: "installation"},
	{Method: "GET", Path: "/api/v1/app/installations/{installation}", Resource: "installation"},
	{Method: "DELETE", Path: "/api/v1/app/installations/{installation}", Resource: "installation"},
	{Method: "PUT", Path: "/api/v1/app/installations/{installation}/suspended", Resource: "installation"},
	{Method: "DELETE", Path: "/api/v1/app/installations/{installation}/suspended", Resource: "installation"},
	{Method: "PATCH", Path: "/api/v1/app/installations/{installation}/repositories", Resource: "installation"},
	{Method: "POST", Path: "/api/v1/app/installations/{installation}/access_tokens", Resource: "installation_token"},
	{Method: "DELETE", Path: "/api/v1/installation/token", Resource: "installation_token"},
	{Method: "GET", Path: "/api/v1/installation/repositories", Resource: "repository"},
	{Method: "GET", Path: "/api/v1/orgs/{org}", Resource: "organization"},
	{Method: "GET", Path: "/api/v1/orgs/{org}/teams", Resource: "team"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}", Resource: "repository"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/collaborators", Resource: "collaborator"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/branches/{branch}", Resource: "branch"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/tags/{tag}", Resource: "tag"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/commits/{sha}", Resource: "commit"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/git/trees/{sha}", Resource: "tree"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/git/blobs/{sha}", Resource: "blob"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/labels", Resource: "label"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/milestones", Resource: "milestone"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/issues", Resource: "issue"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/issues/{number}/comments", Resource: "issue_comment"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/pulls", Resource: "pull_request"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/pulls/{number}/reviews", Resource: "pull_request_review"},
	{Method: "GET", Path: "/api/v1/repos/{owner}/{repo}/pulls/{number}/comments", Resource: "review_comment"},
	{Method: "GET", Path: "/api/v1/notifications", Resource: "notification"},
}
