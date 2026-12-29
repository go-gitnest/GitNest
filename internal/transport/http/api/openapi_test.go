package api

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func repositoryRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../../../.."))
}

func TestRouteTableRequiresStatusCodesAndKnownSchemas(t *testing.T) {
	if err := ValidateRoutes(VersionedRouteTable, RouteSchemaNames()); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRoutes([]RouteDescriptor{{Method: "GET", Path: "/api/v1/example", Resource: "user"}}, RouteSchemaNames()); err == nil {
		t.Fatal("a route without status codes passed validation")
	}
	if err := ValidateRoutes([]RouteDescriptor{{Method: "GET", Path: "/api/v1/example", Resource: "missing", StatusCodes: []int{200}}}, RouteSchemaNames()); err == nil {
		t.Fatal("a route with a missing schema passed validation")
	}
}

func TestCommittedOpenAPIIsCurrentAndLintable(t *testing.T) {
	root := repositoryRoot(t)
	data, err := os.ReadFile(filepath.Join(root, OpenAPIPath))
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckOpenAPI(data); err != nil {
		t.Fatal(err)
	}
	if err := ValidateOpenAPIDocument(data); err != nil {
		t.Fatal(err)
	}
}

func TestReferenceIndexDocumentsEveryOperation(t *testing.T) {
	root := repositoryRoot(t)
	openAPI, err := os.ReadFile(filepath.Join(root, OpenAPIPath))
	if err != nil {
		t.Fatal(err)
	}
	index, err := os.ReadFile(filepath.Join(root, "docs/api/index.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateReferenceIndex(openAPI, index); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAPILinterRejectsDanglingSchemaReference(t *testing.T) {
	root := repositoryRoot(t)
	data, err := os.ReadFile(filepath.Join(root, OpenAPIPath))
	if err != nil {
		t.Fatal(err)
	}
	broken := bytes.Replace(data, []byte("#/components/schemas/ErrorResponse"), []byte("#/components/schemas/MissingResponse"), 1)
	if err := ValidateOpenAPIDocument(broken); err == nil {
		t.Fatal("dangling schema reference passed the OpenAPI linter")
	}
}
