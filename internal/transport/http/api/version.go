package api

import (
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
)

// SupportedAPIVersions is the server's negotiated version table.  The path
// version remains authoritative for backwards compatibility, while the
// GitHub-compatible date header is accepted as an alias for the same shape.
var SupportedAPIVersions = map[string]string{
	"v1":         "v1",
	"2022-11-28": "v1",
}

var ErrUnsupportedAPIVersion = errors.New("unsupported API version")

// DeprecationOverlapMinorReleases is the minimum supported overlap before a
// deprecated endpoint may be removed.
const DeprecationOverlapMinorReleases = 2

// NegotiateAPIVersion returns the internal route version for a request.  An
// absent header uses the path version.  Clients may also use /api/v1/... when a
// proxy prevents setting a header.
func NegotiateAPIVersion(r *http.Request) (string, error) {
	pathVersion := pathAPIVersion(r.URL.Path)
	if pathVersion == "" {
		pathVersion = "v1"
	}
	header := strings.TrimSpace(r.Header.Get("X-GitHub-Api-Version"))
	if header == "" {
		mapped, ok := SupportedAPIVersions[pathVersion]
		if !ok {
			return "", ErrUnsupportedAPIVersion
		}
		return mapped, nil
	}
	version, ok := SupportedAPIVersions[header]
	if !ok {
		return "", ErrUnsupportedAPIVersion
	}
	if pathVersion != "" {
		if pathMapped, known := SupportedAPIVersions[pathVersion]; known && pathMapped != version {
			return "", ErrUnsupportedAPIVersion
		}
	}
	return version, nil
}

func pathAPIVersion(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "api" && (strings.HasPrefix(parts[i+1], "v") || strings.Contains(parts[i+1], "-")) {
			return parts[i+1]
		}
	}
	return ""
}

// VersionMiddleware rejects an explicitly unsupported version before a route
// can run and echoes the selected version for observability.
func VersionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api/health" || r.URL.Path == "/api/ready" {
			next.ServeHTTP(w, r)
			return
		}
		version, err := NegotiateAPIVersion(r)
		if err != nil {
			WriteAPIError(w, http.StatusBadRequest, "this API version is not supported")
			return
		}
		w.Header().Set("X-GitHub-Api-Version", version)
		// Date-style path prefixes are accepted for clients that cannot set a
		// header.  Internally all currently supported dates share /api/v1.
		pathVersion := pathAPIVersion(r.URL.Path)
		if pathVersion != "" && pathVersion != version {
			oldPrefix := "/api/" + pathVersion
			r.URL.Path = "/api/" + version + strings.TrimPrefix(r.URL.Path, oldPrefix)
		}
		next.ServeHTTP(w, r)
	})
}

// DeprecatedRoute describes one route kept alive during the overlap window.
type DeprecatedRoute struct {
	Prefix        string
	Sunset        string
	Documentation string
}

type deprecationCounter struct{ value atomic.Uint64 }

var deprecatedUse deprecationCounter

func DeprecatedEndpointCount() uint64 { return deprecatedUse.value.Load() }

// DeprecationMiddleware adds the contract headers to a matching route and
// increments the process counter.  The policy requires at least two minor
// releases of overlap before removal, which is recorded by the route owner.
func DeprecationMiddleware(route DeprecatedRoute, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if route.Prefix != "" && strings.HasPrefix(r.URL.Path, route.Prefix) {
			w.Header().Set("Deprecation", "true")
			if route.Sunset != "" {
				w.Header().Set("Sunset", route.Sunset)
			}
			if route.Documentation != "" {
				w.Header().Set("Link", "<"+route.Documentation+">; rel=\"deprecation\"")
			}
			deprecatedUse.value.Add(1)
		}
		next.ServeHTTP(w, r)
	})
}
