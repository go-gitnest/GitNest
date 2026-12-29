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
