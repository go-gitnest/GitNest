package api

//go:generate go run ../../../../cmd/api-docs

// The OpenAPI description is intentionally built without a third-party
// schema package. The route catalogue and the explicit response projections
// are already the public contract, so reflecting those two registries keeps
// generation in lockstep with the handlers and makes the output reproducible.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
)

const openAPIVersion = "3.1.0"

var routeParameterPattern = regexp.MustCompile(`\{([^{}]+)\}`)

// OpenAPIPath is the committed artifact location relative to the repository
// root. The command in cmd/api-docs uses the same constant as the stale-doc
// test, so a moved artifact cannot silently create two sources of truth.
const OpenAPIPath = "docs/api/openapi.json"

// RouteSchemaNames returns the schema registry used by the generator. It is
// exported for CI checks that want to validate a custom route catalogue.
func RouteSchemaNames() map[string]bool {
	result := make(map[string]bool, len(PublicResponseTypes))
	for _, typ := range PublicResponseTypes {
		result[typ.Name()] = true
	}
	return result
}

// ValidateRoutes checks the metadata needed to produce a useful OpenAPI
// document. In particular, status codes and response schemas are mandatory.
// A route added without either is a generation error rather than an incomplete
// contract committed by accident.
func ValidateRoutes(routes []RouteDescriptor, schemas map[string]bool) error {
	seen := make(map[string]bool, len(routes))
	for index, route := range routes {
		method := strings.ToUpper(strings.TrimSpace(route.Method))
		if method == "" || route.Path == "" || route.Resource == "" {
			return fmt.Errorf("route %d must have method, path, and resource", index)
		}
		if !strings.HasPrefix(route.Path, "/api/v1/") {
			return fmt.Errorf("route %s %s is not versioned", method, route.Path)
		}
		if !routeParameterPattern.MatchString(route.Path) && strings.ContainsAny(route.Path, "{}") {
			return fmt.Errorf("route %s %s has malformed path parameters", method, route.Path)
		}
		key := method + " " + route.Path
		if seen[key] {
			return fmt.Errorf("duplicate route %s", key)
		}
		seen[key] = true
		if len(route.StatusCodes) == 0 {
			return fmt.Errorf("route %s has no documented status codes", key)
		}
		for _, status := range route.StatusCodes {
			if status < 100 || status > 599 {
				return fmt.Errorf("route %s has invalid status code %d", key, status)
			}
		}
		response := responseSchemaName(route)
		if response == "" {
			return fmt.Errorf("route %s references unknown resource %q", key, route.Resource)
		}
		if !schemas[response] {
			return fmt.Errorf("route %s references missing schema %q", key, response)
		}
	}
	return nil
}

func responseSchemaName(route RouteDescriptor) string {
	if route.Response != "" {
		return route.Response
	}
	return resourceSchemaNames[route.Resource]
}

var resourceSchemaNames = map[string]string{
	"user":                  "UserResponse",
	"organization":          "OrganizationResponse",
	"team":                  "TeamResponse",
	"repository":            "RepositoryResponse",
	"collaborator":          "CollaboratorResponse",
	"branch":                "BranchResponse",
	"tag":                   "TagResponse",
	"commit":                "CommitResponse",
	"tree":                  "TreeResponse",
	"blob":                  "BlobResponse",
	"label":                 "LabelResponse",
	"milestone":             "MilestoneResponse",
	"issue":                 "IssueResponse",
	"issue_comment":         "IssueCommentResponse",
	"pull_request":          "PullRequestResponse",
	"pull_request_review":   "PullRequestReviewResponse",
	"review_comment":        "ReviewCommentResponse",
	"release":               "ReleaseResponse",
	"release_asset":         "ReleaseAssetResponse",
	"check_run":             "CheckRunResponse",
	"check_suite":           "CheckSuiteResponse",
	"workflow_run":          "WorkflowRunResponse",
	"notification":          "NotificationResponse",
	"hook":                  "HookResponse",
	"hook_delivery":         "HookDeliveryResponse",
	"app":                   "AppResponse",
	"installation":          "InstallationResponse",
	"access_token_metadata": "AccessTokenMetadataResponse",
	"oauth_app":             "OAuthAppResponse",
	"oauth_authorization":   "OAuthAuthorizationResponse",
	"installation_token":    "InstallationTokenResponse",
}

// GenerateOpenAPIJSON returns a pretty-printed, newline-terminated OpenAPI
// document. encoding/json sorts map keys, while the route and response
// registries are iterated in their declared order, giving byte-identical
// output across runs and processes.
func GenerateOpenAPIJSON(routes []RouteDescriptor) ([]byte, error) {
	if routes == nil {
		routes = VersionedRouteTable
	}
	if err := ValidateRoutes(routes, RouteSchemaNames()); err != nil {
		return nil, err
	}

	schemas, err := responseSchemas()
	if err != nil {
		return nil, err
	}
	paths := make(map[string]any)
	for _, route := range routes {
		method := strings.ToLower(route.Method)
		operation := map[string]any{
			"operationId":    operationID(route),
			"summary":        summary(route),
			"parameters":     pathParameters(route.Path),
			"responses":      responseDefinitions(route),
			"x-curl-example": curlExample(route),
		}
		if strings.EqualFold(route.Method, "GET") {
			operation["security"] = []any{map[string]any{"bearerAuth": []any{}}}
		}
		item, ok := paths[route.Path].(map[string]any)
		if !ok {
			item = make(map[string]any)
			paths[route.Path] = item
		}
		item[method] = operation
	}

	document := map[string]any{
		"openapi": openAPIVersion,
		"info": map[string]any{
			"title":       "GitNest REST API",
			"version":     "v1",
			"description": "The versioned GitNest REST surface. JSON response fields are additive within a version and unknown fields must be ignored by clients.",
		},
		"servers": []any{map[string]any{"url": "http://localhost:8080"}},
		"paths":   paths,
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"bearerAuth": map[string]any{
					"type":         "http",
					"scheme":       "bearer",
					"bearerFormat": "personal-access-token",
				},
			},
			"schemas": schemas,
		},
	}
	encoded, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode OpenAPI document: %w", err)
	}
	return append(encoded, '\n'), nil
}

// WriteOpenAPI writes the generated document and its generated human index.
// The caller supplies the repository root so generation is usable from both a
// checkout and a CI temporary directory.
func WriteOpenAPI(root string) error {
	data, err := GenerateOpenAPIJSON(nil)
	if err != nil {
		return err
	}
	docsDir := root + "/docs/api"
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		return fmt.Errorf("create API docs directory: %w", err)
	}
	if err := os.WriteFile(root+"/"+OpenAPIPath, data, 0o644); err != nil {
		return fmt.Errorf("write OpenAPI document: %w", err)
	}
	index, err := GenerateReferenceIndex(data)
	if err != nil {
		return err
	}
	if err := os.WriteFile(docsDir+"/index.md", []byte(index), 0o644); err != nil {
		return fmt.Errorf("write API reference index: %w", err)
	}
	return nil
}

// CheckOpenAPI compares a generated document with a committed artifact.
func CheckOpenAPI(committed []byte) error {
	generated, err := GenerateOpenAPIJSON(nil)
	if err != nil {
		return err
	}
	if !bytes.Equal(generated, committed) {
		return errors.New("docs/api/openapi.json is stale; run go run ./cmd/api-docs")
	}
	return nil
}

func operationID(route RouteDescriptor) string {
	parts := strings.FieldsFunc(route.Path, func(r rune) bool { return r == '/' || r == '{' || r == '}' })
	for i := range parts {
		parts[i] = strings.ReplaceAll(parts[i], "-", "_")
	}
	return strings.ToLower(route.Method) + "_" + strings.Join(parts, "_")
}

func summary(route RouteDescriptor) string {
	if route.Description != "" {
		return route.Description
	}
	return strings.ToUpper(route.Method) + " " + route.Path
}

func pathParameters(path string) []any {
	matches := routeParameterPattern.FindAllStringSubmatch(path, -1)
	parameters := make([]any, 0, len(matches))
	for _, match := range matches {
		parameters = append(parameters, map[string]any{
			"name": match[1], "in": "path", "required": true,
			"schema": map[string]any{"type": "string"},
		})
	}
	return parameters
}

func responseDefinitions(route RouteDescriptor) map[string]any {
	result := make(map[string]any, len(route.StatusCodes))
	response := responseSchemaName(route)
	for _, status := range route.StatusCodes {
		code := fmt.Sprintf("%d", status)
		definition := map[string]any{"description": statusDescription(status)}
		if status >= 400 && status != 204 {
			result[code] = map[string]any{
				"description": statusDescription(status),
				"content": map[string]any{
					"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/ErrorResponse"}},
				},
			}
		} else if status != 204 && response != "" {
			result[code] = map[string]any{
				"description": statusDescription(status),
				"content": map[string]any{
					"application/json": map[string]any{
						"schema": responseReference(response, isCollection(route)),
					},
				},
			}
		} else {
			result[code] = definition
		}
	}
	return result
}

func responseReference(name string, collection bool) map[string]any {
	ref := map[string]any{"$ref": "#/components/schemas/" + name}
	if collection {
		return map[string]any{"type": "array", "items": ref}
	}
	return ref
}

func isCollection(route RouteDescriptor) bool {
	path := strings.TrimSuffix(route.Path, "/")
	if strings.HasSuffix(path, "}/comments") || strings.HasSuffix(path, "}/reviews") {
		return true
	}
	last := path[strings.LastIndex(path, "/")+1:]
	return last == "tokens" || last == "teams" || last == "collaborators" || last == "labels" ||
		last == "milestones" || last == "issues" || last == "pulls" || last == "notifications" ||
		last == "installations" || last == "repositories" || last == "authorized-apps" ||
		last == "oauth-authorizations"
}

func statusDescription(status int) string {
	switch status {
	case 200:
		return "Successful response"
	case 201:
		return "Resource created"
	case 204:
		return "Successful response with no body"
	case 400:
		return "The request is invalid"
	case 401:
		return "Authentication is required"
	case 403:
		return "The authenticated caller is not permitted"
	case 404:
		return "The resource was not found or is not visible"
	case 409:
		return "The resource state conflicts with the request"
	case 422:
		return "Validation failed"
	case 429:
		return "The rate limit was exceeded"
	default:
		return httpStatusText(status)
	}
}

func httpStatusText(status int) string {
	texts := map[int]string{500: "The server could not complete the request", 503: "The service is unavailable"}
	if text, ok := texts[status]; ok {
		return text
	}
	return fmt.Sprintf("HTTP status %d", status)
}

func curlExample(route RouteDescriptor) string {
	path := route.Path
	matches := routeParameterPattern.FindAllStringSubmatch(path, -1)
	assignments := make([]string, 0, len(matches))
	for _, match := range matches {
		path = strings.ReplaceAll(path, match[0], "${"+match[1]+"}")
		assignments = append(assignments, match[1]+"='"+curlParameterValue(match[1])+"'")
	}
	parts := []string{"curl", "-sS", "-H", "'Accept: application/json'"}
	if route.Method != "GET" {
		parts = append(parts, "-X", route.Method)
	}
	if route.Method == "POST" || route.Method == "PATCH" || route.Method == "PUT" {
		parts = append(parts, "-H", "'Content-Type: application/json'", "-d", "'{}'")
	}
	parts = append(parts, "\"http://localhost:8080"+path+"\"")
	prefix := ""
	if len(assignments) > 0 {
		prefix = strings.Join(assignments, "; ") + "; "
	}
	return prefix + strings.Join(parts, " ")
}

func curlParameterValue(name string) string {
	switch strings.ToLower(name) {
	case "owner", "org":
		return "acme"
	case "repo":
		return "widgets"
	case "branch":
		return "main"
	case "sha":
		return "HEAD"
	case "number":
		return "1"
	default:
		return strings.ToUpper(name)
	}
}

func responseSchemas() (map[string]any, error) {
	result := make(map[string]any, len(PublicResponseTypes)+4)
	queue := append([]reflect.Type(nil), PublicResponseTypes...)
	publicPackage := reflect.TypeOf(UserResponse{}).PkgPath()
	for len(queue) > 0 {
		typ := queue[0]
		queue = queue[1:]
		if typ.Kind() != reflect.Struct || typ == reflect.TypeOf(APITimestamp{}) || result[typ.Name()] != nil {
			continue
		}
		result[typ.Name()] = schemaForType(typ)
		for i := 0; i < typ.NumField(); i++ {
			fieldType := typ.Field(i).Type
			for fieldType.Kind() == reflect.Pointer || fieldType.Kind() == reflect.Slice || fieldType.Kind() == reflect.Array {
				fieldType = fieldType.Elem()
			}
			if fieldType.Kind() == reflect.Struct && fieldType.PkgPath() == publicPackage && fieldType != reflect.TypeOf(APITimestamp{}) {
				queue = append(queue, fieldType)
			}
		}
	}
	return result, nil
}

func schemaForType(typ reflect.Type) map[string]any {
	if typ == reflect.TypeOf(APITimestamp{}) {
		return map[string]any{"type": "string", "format": "date-time"}
	}
	if typ.Kind() == reflect.Pointer {
		return schemaForType(typ.Elem())
	}
	if typ.Kind() != reflect.Struct {
		return map[string]any{"type": openAPIPrimitive(typ.Kind())}
	}
	properties := make(map[string]any)
	required := make([]string, 0, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		tag := strings.Split(field.Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" || !field.IsExported() {
			continue
		}
		properties[tag] = schemaForField(field.Type)
		if !strings.Contains(field.Tag.Get("json"), ",omitempty") && field.Type.Kind() != reflect.Pointer {
			required = append(required, tag)
		}
	}
	schema := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		sort.Strings(required)
		schema["required"] = required
	}
	return schema
}

func schemaForField(typ reflect.Type) map[string]any {
	if typ == reflect.TypeOf(APITimestamp{}) {
		return map[string]any{"type": "string", "format": "date-time"}
	}
	if typ.Kind() == reflect.Pointer {
		inner := schemaForField(typ.Elem())
		if kind, ok := inner["type"].(string); ok {
			inner["type"] = []string{kind, "null"}
		} else {
			inner = map[string]any{"anyOf": []any{inner, map[string]any{"type": "null"}}}
		}
		return inner
	}
	if typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array {
		return map[string]any{"type": "array", "items": schemaForField(typ.Elem())}
	}
	if typ.Kind() == reflect.Map {
		return map[string]any{"type": "object", "additionalProperties": schemaForField(typ.Elem())}
	}
	if typ.Kind() == reflect.Struct {
		return map[string]any{"$ref": "#/components/schemas/" + typ.Name()}
	}
	return map[string]any{"type": openAPIPrimitive(typ.Kind())}
}

func openAPIPrimitive(kind reflect.Kind) string {
	switch kind {
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "integer"
	case reflect.Float32, reflect.Float64:
		return "number"
	default:
		return "string"
	}
}
