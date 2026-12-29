package expr

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEvaluateCoercionTruthinessAndContexts(t *testing.T) {
	ctx := Context{
		GitHub:  map[string]any{"ref": "refs/heads/main"},
		Env:     map[string]string{"MODE": "test"},
		Secrets: map[string]string{"TOKEN": "present"},
		Needs:   map[string]any{"build": map[string]any{"result": "success"}},
	}
	tests := []struct {
		expression string
		want       any
	}{
		{"github.ref == 'refs/heads/main'", true},
		{"env.MODE == 'TEST'", true},
		{"'1' == 1", true},
		{"false == 0", true},
		{"'' == null", true},
		{"!false && (true || false)", true},
		{"unknown.property", ""},
		{"secrets.MISSING", ""},
		{"secrets.TOKEN", "present"},
		{"needs.build.result == 'success'", true},
	}
	for _, test := range tests {
		got, err := Evaluate(test.expression, ctx)
		if err != nil {
			t.Errorf("Evaluate(%q): %v", test.expression, err)
			continue
		}
		if got != test.want {
			t.Errorf("Evaluate(%q) = %#v, want %#v", test.expression, got, test.want)
		}
	}
	for _, test := range []struct {
		value any
		want  bool
	}{
		{false, false}, {true, true}, {0, false}, {1, true}, {"", false}, {"x", true}, {nil, false},
	} {
		if got := truthy(test.value); got != test.want {
			t.Errorf("truthy(%#v) = %v, want %v", test.value, got, test.want)
		}
	}
}

func TestSecretAllowlistHidesUnpassedValues(t *testing.T) {
	got, err := Evaluate("secrets.HIDDEN", Context{
		Secrets:        map[string]string{"VISIBLE": "one", "HIDDEN": "two"},
		AllowedSecrets: map[string]bool{"VISIBLE": true},
	})
	if err != nil || got != "" {
		t.Fatalf("unpassed secret = %#v, %v, want empty", got, err)
	}
}

func TestEvaluateFunctionsAndStatus(t *testing.T) {
	tests := []struct {
		expression string
		context    Context
		want       any
	}{
		{"contains('Hello World', 'world')", Context{}, true},
		{"contains(fromJSON('[1,2,3]'), 2)", Context{}, true},
		{"startsWith('feature/x', 'FEATURE')", Context{}, true},
		{"endsWith('feature/x', '/X')", Context{}, true},
		{"format('{0}-{1}', 'a', 2)", Context{}, "a-2"},
		{"join(fromJSON('[\"a\",\"b\"]'), ':')", Context{}, "a:b"},
		{"toJSON(fromJSON('{\"a\":1}'))", Context{}, `{"a":1}`},
		{"fromJSON('{\"ok\":true}').ok", Context{}, true},
		{"success()", Context{}, true},
		{"failure()", Context{Status: "failure"}, true},
		{"cancelled()", Context{Cancelled: true}, true},
		{"always()", Context{Status: "failure"}, true},
	}
	for _, test := range tests {
		got, err := Evaluate(test.expression, test.context)
		if err != nil {
			t.Errorf("Evaluate(%q): %v", test.expression, err)
			continue
		}
		if got != test.want {
			t.Errorf("Evaluate(%q) = %#v, want %#v", test.expression, got, test.want)
		}
	}
}

func TestHashFilesIsWorkspaceConfinedAndBounded(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "b.txt"), []byte("beta"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := Evaluate("hashFiles('**/*.txt')", Context{Workspace: root, Hash: HashLimits{MaxFiles: 2, MaxBytes: 100}})
	if err != nil || got == "" {
		t.Fatalf("hashFiles = %#v, %v", got, err)
	}
	if _, err := Evaluate("hashFiles('../outside')", Context{Workspace: root}); !errors.Is(err, ErrWorkspace) {
		t.Fatalf("traversal error = %v, want ErrWorkspace", err)
	}
	if _, err := Evaluate("hashFiles('**')", Context{Workspace: root, Hash: HashLimits{MaxFiles: 1, MaxBytes: 100}}); !errors.Is(err, ErrHashFilesLimit) {
		t.Fatalf("file cap error = %v, want ErrHashFilesLimit", err)
	}
}

func TestMaskerRedactsPlainBase64AndJSONEscapedSecrets(t *testing.T) {
	secret := "line-one\nline-two"
	masker := NewMasker(secret)
	plain := strings.ReplaceAll(secret, "\n", "\\n")
	encoded := base64.StdEncoding.EncodeToString([]byte(secret))
	output := masker.Mask(secret + " " + encoded + " " + plain)
	if strings.Contains(output, "line-one") || strings.Contains(output, encoded) || strings.Contains(output, plain) {
		t.Fatalf("masked output still contains secret material: %q", output)
	}
}

func TestMalformedExpressionReturnsParseError(t *testing.T) {
	for _, source := range []string{"!", "contains(", "${{ github.ref", "github.ref =="} {
		if _, err := Evaluate(source, Context{}); !errors.Is(err, ErrParse) {
			t.Errorf("Evaluate(%q) error = %v, want ErrParse", source, err)
		}
	}
}
