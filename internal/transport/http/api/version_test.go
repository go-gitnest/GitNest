package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestW4ErrorMapperUsesOneStableEnvelope(t *testing.T) {
	for _, test := range []struct {
		status  int
		message string
		fields  []FieldError
	}{
		{http.StatusUnauthorized, "not authenticated", nil},
		{http.StatusForbidden, "forbidden", nil},
		{http.StatusNotFound, "not found", nil},
		{http.StatusConflict, "conflict", nil},
		{http.StatusUnprocessableEntity, "validation failed", []FieldError{{Resource: "Issue", Field: "title", Code: "missing", Message: "title is required"}}},
		{http.StatusTooManyRequests, "too many requests", nil},
	} {
		t.Run(test.message, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			WriteAPIError(recorder, test.status, test.message, test.fields...)
			var body ErrorResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Message != test.message || body.DocumentationURL != DocumentationURL {
				t.Fatalf("body = %+v", body)
			}
			if len(body.Errors) != len(test.fields) {
				t.Fatalf("errors = %+v, want %+v", body.Errors, test.fields)
			}
		})
	}
	recorder := httptest.NewRecorder()
	WriteMappedError(recorder, errors.New("SQL password=secret stack trace"))
	if recorder.Code != http.StatusInternalServerError || strings.Contains(recorder.Body.String(), "secret") {
		t.Fatalf("internal error leaked: %q", recorder.Body.String())
	}
}

func TestVersionNegotiationAcceptsHeaderAndPathForms(t *testing.T) {
	for _, test := range []struct {
		header string
		path   string
		want   string
	}{
		{path: "/api/v1/repos/a/r", want: "v1"},
		{header: "2022-11-28", path: "/api/v1/repos/a/r", want: "v1"},
		{header: "v1", path: "/api/v1/repos/a/r", want: "v1"},
		{path: "/api/2022-11-28/repos/a/r", want: "v1"},
	} {
		r := httptest.NewRequest(http.MethodGet, test.path, nil)
		r.Header.Set("X-GitHub-Api-Version", test.header)
		got, err := NegotiateAPIVersion(r)
		if err != nil || got != test.want {
			t.Errorf("version = %q, err = %v, want %q", got, err, test.want)
		}
	}
}

func TestUnknownVersionIsRejectedWithStableBody(t *testing.T) {
	handler := VersionMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("unsupported version reached the route")
	}))
	r := httptest.NewRequest(http.MethodGet, "/api/v1/repos/a/r", nil)
	r.Header.Set("X-GitHub-Api-Version", "2099-01-01")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, r)
	if recorder.Code != http.StatusBadRequest || recorder.Body.String() != `{"message":"this API version is not supported","documentation_url":"/docs/reference/api"}`+"\n" {
		t.Fatalf("response = %d %q", recorder.Code, recorder.Body.String())
	}
}

func TestDeprecatedRouteEmitsHeadersAndCounts(t *testing.T) {
	before := DeprecatedEndpointCount()
	handler := DeprecationMiddleware(DeprecatedRoute{
		Prefix: "/api/v1/old", Sunset: "Wed, 01 Jan 2030 00:00:00 GMT", Documentation: "/docs/deprecations/old",
	}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/old", nil))
	if recorder.Header().Get("Deprecation") != "true" || recorder.Header().Get("Sunset") == "" || DeprecatedEndpointCount() != before+1 {
		t.Fatalf("headers = %v, count = %d", recorder.Header(), DeprecatedEndpointCount())
	}
}
