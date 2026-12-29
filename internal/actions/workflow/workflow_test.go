package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/go-gitnest/GitNest/internal/gittransport"
)

func TestParseRejectsMalformedDuplicateUnknownAndOversized(t *testing.T) {
	tests := []struct {
		name string
		body string
		want error
	}{
		{"malformed", "on: [push\njobs:", ErrInvalidWorkflow},
		{"duplicate", "on: push\non: pull_request\njobs: {build: {runs-on: ubuntu, steps: [{run: go test}]}}", ErrDuplicateKey},
		{"unknown top-level", "on: push\njobs: {build: {runs-on: ubuntu, steps: [{run: go test}]}}\nwat: true", ErrUnknownKey},
		{"unknown step key", "on: push\njobs: {build: {runs-on: ubuntu, steps: [{run: go test, mystery: true}]}}", ErrInvalidWorkflow},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.body))
			if !errors.Is(err, tt.want) {
				t.Fatalf("Parse() error = %v, want %v", err, tt.want)
			}
		})
	}
	if _, err := ParseWithLimits([]byte("on: push\njobs: {}\n"), Limits{MaxFileBytes: 1}); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("oversized file error = %v", err)
	}
}

func TestParseValidMultiJobWorkflowAndDispatchInputs(t *testing.T) {
	definition, err := Parse([]byte(`name: CI
permissions: read-all
on:
  push:
    branches: [main]
    paths: ["src/**"]
  workflow_dispatch:
    inputs:
      deploy:
        type: boolean
        required: true
      target:
        type: choice
        options: [staging, production]
jobs:
  build:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        go: ["1.22", "1.23"]
    steps:
      - name: test
        run: go test ./...
  deploy:
    needs: build
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(definition.Jobs) != 2 || len(definition.Jobs["build"].Steps) != 1 || definition.On.Push == nil {
		t.Fatalf("unexpected definition: %+v", definition)
	}
	if _, err := definition.ValidateDispatchInputs(map[string]any{"deploy": "sometimes", "target": "staging"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("wrong boolean accepted: %v", err)
	}
	if _, err := definition.ValidateDispatchInputs(map[string]any{"deploy": true, "extra": "x"}); !errors.Is(err, ErrUnknownInput) {
		t.Fatalf("unknown input accepted: %v", err)
	}
	values, err := definition.ValidateDispatchInputs(map[string]any{"deploy": true, "target": "staging"})
	if err != nil || values["deploy"] != true {
		t.Fatalf("valid inputs = %#v, err=%v", values, err)
	}
}

func TestParseRejectsSecretSourcedMatrix(t *testing.T) {
	_, err := Parse([]byte(`on: push
jobs:
  test:
    runs-on: ubuntu
    strategy:
      matrix:
        os: ["${{ secrets.OS }}"]
    steps: [{run: test}]
`))
	if !errors.Is(err, ErrMatrixSecret) {
		t.Fatalf("secret matrix error = %v", err)
	}
}

func TestParseRejectsUnknownNeedsAndCycles(t *testing.T) {
	for _, body := range []string{
		"on: push\njobs:\n  build:\n    needs: missing\n    runs-on: ubuntu\n    steps: [{run: test}]\n",
		"on: push\njobs:\n  a:\n    needs: b\n    runs-on: ubuntu\n    steps: [{run: test}]\n  b:\n    needs: a\n    runs-on: ubuntu\n    steps: [{run: test}]\n",
	} {
		if _, err := Parse([]byte(body)); !errors.Is(err, ErrUnknownNeed) && !errors.Is(err, ErrJobCycle) {
			t.Fatalf("invalid needs graph error = %v", err)
		}
	}
}

func TestTriggerBranchAndPathFilters(t *testing.T) {
	definition, err := Parse([]byte(`on:
  push:
    branches: [main]
    paths: [src/**]
jobs:
  build:
    runs-on: ubuntu
    steps: [{run: test}]
`))
	if err != nil {
		t.Fatal(err)
	}
	if definition.On.Matches(Event{Name: EventPush, Ref: "refs/heads/main", ChangedPaths: []string{"README.md"}}) {
		t.Fatal("non-matching path triggered workflow")
	}
	if !definition.On.Matches(Event{Name: EventPush, Ref: "refs/heads/main", ChangedPaths: []string{"src/main.go"}}) {
		t.Fatal("matching branch/path did not trigger workflow")
	}
	if definition.On.Matches(Event{Name: EventPush, Ref: "refs/heads/feature", ChangedPaths: []string{"src/main.go"}}) {
		t.Fatal("non-matching branch triggered workflow")
	}
}

type discoveryContent struct{ files map[string][]byte }

func (d discoveryContent) ResolveCommit(context.Context, string, string) (string, error) {
	return "abc123", nil
}
func (d discoveryContent) ListTree(context.Context, string, string, string) ([]gittransport.Entry, error) {
	return []gittransport.Entry{{Path: ".github/workflows/a.yml", Type: "file"}, {Path: ".github/workflows/readme.txt", Type: "file"}}, nil
}
func (d discoveryContent) ReadFile(_ context.Context, _, _, path string) (gittransport.File, error) {
	return gittransport.File{Path: path, Content: d.files[path]}, nil
}

func TestDiscoveryReadsTriggeringCommitAndFileNames(t *testing.T) {
	discovery := FileDiscovery{Content: discoveryContent{files: map[string][]byte{
		".github/workflows/a.yml": []byte("on: push\njobs:\n  build:\n    runs-on: ubuntu\n    steps: [{run: test}]\n"),
	}}}
	definitions, err := discovery.Discover(context.Background(), "storage", "refs/heads/feature")
	if err != nil || len(definitions) != 1 {
		t.Fatalf("Discover() = %#v, err=%v", definitions, err)
	}
	if definitions[0].CommitSHA != "abc123" || definitions[0].Path != ".github/workflows/a.yml" {
		t.Fatalf("definition revision = %#v", definitions[0])
	}
}

type missingWorkflowDirectory struct{}

func (missingWorkflowDirectory) ResolveCommit(context.Context, string, string) (string, error) {
	return "abc123", nil
}
func (missingWorkflowDirectory) ListTree(context.Context, string, string, string) ([]gittransport.Entry, error) {
	return nil, gittransport.ErrNotFound
}
func (missingWorkflowDirectory) ReadFile(context.Context, string, string, string) (gittransport.File, error) {
	return gittransport.File{}, gittransport.ErrNotFound
}

func TestDiscoveryTreatsMissingWorkflowDirectoryAsEmpty(t *testing.T) {
	definitions, err := Discover(context.Background(), missingWorkflowDirectory{}, "storage", "main")
	if err != nil || len(definitions) != 0 {
		t.Fatalf("missing workflow directory = %#v, err=%v", definitions, err)
	}
}
