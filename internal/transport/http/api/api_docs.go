package api

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// ValidateOpenAPIDocument performs the CI checks that a generic linter would
// otherwise provide. It checks every operation has status responses and walks
// every $ref to ensure the target component exists.
func ValidateOpenAPIDocument(data []byte) error {
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("parse OpenAPI document: %w", err)
	}
	if document["openapi"] != openAPIVersion {
		return fmt.Errorf("openapi version = %v, want %s", document["openapi"], openAPIVersion)
	}
	components, _ := document["components"].(map[string]any)
	schemas, _ := components["schemas"].(map[string]any)
	paths, ok := document["paths"].(map[string]any)
	if !ok || len(paths) == 0 {
		return fmt.Errorf("OpenAPI document has no paths")
	}
	for path, rawItem := range paths {
		item, ok := rawItem.(map[string]any)
		if !ok {
			return fmt.Errorf("path %s is not an object", path)
		}
		for method, rawOperation := range item {
			if !isHTTPMethod(method) {
				continue
			}
			operation, ok := rawOperation.(map[string]any)
			if !ok {
				return fmt.Errorf("operation %s %s is not an object", method, path)
			}
			responses, ok := operation["responses"].(map[string]any)
			if !ok || len(responses) == 0 {
				return fmt.Errorf("operation %s %s has no status responses", method, path)
			}
			if example, ok := operation["x-curl-example"].(string); !ok || strings.TrimSpace(example) == "" {
				return fmt.Errorf("operation %s %s has no curl example", method, path)
			}
		}
	}
	if err := validateRefs(document, schemas); err != nil {
		return err
	}
	return nil
}

func validateRefs(value any, schemas map[string]any) error {
	switch current := value.(type) {
	case map[string]any:
		for key, child := range current {
			if key == "$ref" {
				ref, ok := child.(string)
				if !ok || !strings.HasPrefix(ref, "#/components/schemas/") {
					return fmt.Errorf("unsupported schema reference %v", child)
				}
				name := strings.TrimPrefix(ref, "#/components/schemas/")
				if _, ok := schemas[name]; !ok {
					return fmt.Errorf("dangling schema reference %q", ref)
				}
			}
			if err := validateRefs(child, schemas); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range current {
			if err := validateRefs(child, schemas); err != nil {
				return err
			}
		}
	}
	return nil
}

func isHTTPMethod(method string) bool {
	switch method {
	case "get", "post", "put", "patch", "delete", "head", "options", "trace":
		return true
	default:
		return false
	}
}

// GenerateReferenceIndex turns the OpenAPI operations into a stable Markdown
// reference. The hand-written topic pages are linked from the generated index,
// while each operation retains the exact route-pattern parameters in its curl
// example.
func GenerateReferenceIndex(data []byte) (string, error) {
	if err := ValidateOpenAPIDocument(data); err != nil {
		return "", err
	}
	var document struct {
		Paths map[string]map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return "", fmt.Errorf("parse OpenAPI paths: %w", err)
	}
	paths := make([]string, 0, len(document.Paths))
	for path := range document.Paths {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var out strings.Builder
	out.WriteString("# GitNest API reference\n\n")
	out.WriteString("This page is generated from [openapi.json](openapi.json). The supported JSON versions preserve field names and types. Clients must ignore additive unknown fields. Read the topic pages for [authentication](authentication.md), [pagination](pagination.md), [conditional requests](conditional-requests.md), [rate limits](rate-limits.md), [errors](errors.md), [versioning](versioning.md), [deprecation](deprecation.md), [webhook verification](webhook-verification.md), and [app authentication](app-authentication.md).\n\n")
	lastGroup := ""
	for _, path := range paths {
		group := pathGroup(path)
		if group != lastGroup {
			if lastGroup != "" {
				out.WriteString("\n")
			}
			out.WriteString("## " + group + "\n\n")
			lastGroup = group
		}
		methods := make([]string, 0)
		for method := range document.Paths[path] {
			if isHTTPMethod(method) {
				methods = append(methods, method)
			}
		}
		sort.Strings(methods)
		for _, method := range methods {
			op := document.Paths[path][method]
			example, _ := op["x-curl-example"].(string)
			summary, _ := op["summary"].(string)
			out.WriteString("### " + strings.ToUpper(method) + " `" + path + "`\n\n")
			if summary != "" {
				out.WriteString(summary + "\n\n")
			}
			out.WriteString("```sh\n" + example + "\n```\n\n")
		}
	}
	return out.String(), nil
}

func pathGroup(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 3 {
		return "general"
	}
	return parts[2]
}

var curlParameterPattern = regexp.MustCompile(`\$\{([^}]+)\}`)

// ValidateReferenceIndex verifies the generated prose still documents every
// OpenAPI operation and that each example uses the same parameter names as its
// route pattern. This is intentionally independent from Markdown formatting.
func ValidateReferenceIndex(openAPI, index []byte) error {
	var document struct {
		Paths map[string]map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(openAPI, &document); err != nil {
		return err
	}
	text := string(index)
	for path, methods := range document.Paths {
		for method, operation := range methods {
			if !isHTTPMethod(method) {
				continue
			}
			marker := strings.ToUpper(method) + " `" + path + "`"
			if !strings.Contains(text, marker) {
				return fmt.Errorf("reference index is missing %s %s", method, path)
			}
			example, _ := operation["x-curl-example"].(string)
			want := routeParameterPattern.FindAllStringSubmatch(path, -1)
			got := curlParameterPattern.FindAllStringSubmatch(example, -1)
			if len(want) != len(got) {
				return fmt.Errorf("example for %s %s has mismatched path parameters", method, path)
			}
			for i := range want {
				if want[i][1] != got[i][1] {
					return fmt.Errorf("example for %s %s uses parameter %q, want %q", method, path, got[i][1], want[i][1])
				}
			}
		}
	}
	return nil
}
