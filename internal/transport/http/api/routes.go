package api

// RouteDescriptor is the versioned public route catalogue.  It is metadata
// only.  Registration remains in the neighbouring handler files so existing
// service wiring and authorization paths stay intact.
type RouteDescriptor struct {
	Method      string
	Path        string
	Resource    string
	StatusCodes []int
	Response    string
	Description string
}

// route keeps the route catalogue compact while making the status contract
// explicit. A descriptor without status codes is rejected by ValidateRoutes,
// rather than silently receiving a guessed response in the generated document.
func route(method, path, resource string, statuses ...int) RouteDescriptor {
	return RouteDescriptor{Method: method, Path: path, Resource: resource, StatusCodes: statuses}
}

// VersionedRouteTable names implemented routes and the response family they
// use.  Future resources have response schemas in rest_plumbing.go but are not
// listed here until their domain services exist.
var VersionedRouteTable = []RouteDescriptor{
	route("GET", "/api/v1/user", "user", 200, 401),
	route("POST", "/api/v1/user/tokens", "access_token_metadata", 201, 401, 422),
	route("GET", "/api/v1/user/tokens", "access_token_metadata", 200, 401),
	route("DELETE", "/api/v1/user/tokens/{token}", "access_token_metadata", 204, 401, 404),
	route("POST", "/api/v1/user/oauth-apps", "oauth_app", 201, 401, 422),
	route("GET", "/api/v1/user/authorized-apps", "oauth_authorization", 200, 401),
	route("DELETE", "/api/v1/user/authorized-apps/{client_id}", "oauth_authorization", 204, 401, 404),
	route("GET", "/api/v1/orgs/{org}/oauth-authorizations", "oauth_authorization", 200, 401, 404),
	route("POST", "/api/v1/apps", "app", 201, 401, 422),
	route("GET", "/api/v1/apps/{app}", "app", 200, 401, 404),
	route("POST", "/api/v1/apps/{app}/installations", "installation", 201, 401, 404, 422),
	route("GET", "/api/v1/app", "app", 200, 401, 404),
	route("GET", "/api/v1/app/installations", "installation", 200, 401),
	route("GET", "/api/v1/app/installations/{installation}", "installation", 200, 401, 404),
	route("DELETE", "/api/v1/app/installations/{installation}", "installation", 204, 401, 404),
	route("PUT", "/api/v1/app/installations/{installation}/suspended", "installation", 200, 401, 404, 422),
	route("DELETE", "/api/v1/app/installations/{installation}/suspended", "installation", 200, 401, 404),
	route("PATCH", "/api/v1/app/installations/{installation}/repositories", "installation", 200, 401, 404, 422),
	route("POST", "/api/v1/app/installations/{installation}/access_tokens", "installation_token", 201, 401, 404),
	route("DELETE", "/api/v1/installation/token", "installation_token", 204, 401, 404),
	route("GET", "/api/v1/installation/repositories", "repository", 200, 401),
	route("GET", "/api/v1/orgs/{org}", "organization", 200, 401, 404),
	route("GET", "/api/v1/orgs/{org}/teams", "team", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}", "repository", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/collaborators", "collaborator", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/branches/{branch}", "branch", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/tags/{tag}", "tag", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/commits/{sha}", "commit", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/git/trees/{sha}", "tree", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/git/blobs/{sha}", "blob", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/labels", "label", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/milestones", "milestone", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/issues", "issue", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/issues/{number}/comments", "issue_comment", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/pulls", "pull_request", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/pulls/{number}/reviews", "pull_request_review", 200, 401, 404),
	route("GET", "/api/v1/repos/{owner}/{repo}/pulls/{number}/comments", "review_comment", 200, 401, 404),
	route("GET", "/api/v1/notifications", "notification", 200, 401),
}
