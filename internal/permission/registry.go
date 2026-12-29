// Package permission defines the resource names that credentials can grant.
package permission

const (
	Contents       = "contents"
	Metadata       = "metadata"
	Issues         = "issues"
	Packages       = "packages"
	Organization   = "organization"
	PullRequests   = "pull_requests"
	Checks         = "checks"
	Actions        = "actions"
	Administration = "administration"
)

type Levels struct {
	Read  bool
	Write bool
}

var registry = map[string]Levels{
	Contents: {true, true}, Metadata: {true, false}, Issues: {true, true},
	Packages: {true, true}, Organization: {true, true}, PullRequests: {true, true},
	Checks: {true, true}, Actions: {true, true}, Administration: {true, true},
}

// Resource returns the canonical permission name, including spellings accepted
// by earlier fine-grained tokens and the GitHub members permission.
func Resource(name string) string {
	switch name {
	case "repository", "code":
		return Contents
	case "organizations", "members":
		return Organization
	default:
		return name
	}
}

func Lookup(resource string) (Levels, bool) {
	levels, ok := registry[Resource(resource)]
	return levels, ok
}

func Valid(resource, level string) bool {
	levels, ok := Lookup(resource)
	if !ok {
		return false
	}
	switch level {
	case "read":
		return levels.Read
	case "write":
		return levels.Write
	default:
		return false
	}
}
