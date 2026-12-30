package actions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/scheduler"
	"github.com/go-gitnest/GitNest/internal/actions/workflow"
)

// Only fixture scripts use this command factory. Production always makes a
// namespace for each step.
func fixtureExecutor(config ExecutorConfig) *Executor {
	executor := NewExecutor(config)
	executor.hostWorkspace = true
	executor.command = func(step stepCommand) (*exec.Cmd, error) {
		name, args, err := shellCommand(step.shell, filepath.Join(step.workspace, step.script))
		if err != nil {
			return nil, err
		}
		for _, path := range shellPaths(name) {
			if _, err := os.Stat(path); err == nil {
				cmd := exec.Command(path, args...)
				cmd.Dir = filepath.Join(step.workspace, step.directory)
				cmd.Env = environmentList(step.env)
				return cmd, nil
			}
		}
		return nil, fmt.Errorf("%w: %s", ErrShellUnavailable, name)
	}
	return executor
}

var fixtureJob = scheduler.Job{ID: "log-job", JobID: "build", RunID: "fixture-run", Attempt: 1}

func executeFixture(t *testing.T, definition string, config ExecutorConfig) (ExecutionResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return fixtureExecutor(config).Execute(ctx, testDefinition(t, definition), fixtureJob)
}

func TestExecutorEnvironmentAndCommandFiles(t *testing.T) {
	t.Setenv("GITNEST_DATABASE_URL", "parent-database-value")
	t.Setenv("GITNEST_SECRET_KEY", "parent-instance-key")
	t.Setenv("TEST_CALLER_ENV", "parent-caller-value")
	result, err := executeFixture(t, `on: push
env:
  WORKFLOW_ONLY: workflow
  JOB_WINS: workflow
  STEP_WINS: workflow
  RUNTIME_WINS: workflow
defaults:
  run:
    shell: sh
jobs:
  build:
    runs-on: linux
    env:
      JOB_WINS: job
      STEP_WINS: job
      RUNTIME_WINS: job
    steps:
      - id: prepare
        env:
          STEP_WINS: step
          RUNTIME_WINS: step
          GITHUB_JOB: fake
        run: |
          printf '%s %s %s %s %s\n' "$WORKFLOW_ONLY" "$JOB_WINS" "$STEP_WINS" "$RUNTIME_WINS" "$GITHUB_JOB"
          test -z "${GITNEST_DATABASE_URL+x}${GITNEST_SECRET_KEY+x}${TEST_CALLER_ENV+x}"
          mkdir -p sub/bin
          printf '#!/bin/sh\necho carried-from-path\n' > sub/bin/fixture-command
          chmod +x sub/bin/fixture-command
          printf '%s\n' "$GITHUB_WORKSPACE/sub/bin" >> "$GITHUB_PATH"
          printf 'NEXT=carried-from-env\nGITHUB_JOB=fake\n' >> "$GITHUB_ENV"
          printf 'value=from-output<<literal\n' >> "$GITHUB_OUTPUT"
      - name: consume
        working-directory: sub
        if: ${{ steps.prepare.outputs.value == 'from-output<<literal' }}
        env:
          FROM_OUTPUT: ${{ steps.prepare.outputs.value }}
        run: |
          fixture-command
          printf '%s %s %s %s %s\n' "${PWD##*/}" "$NEXT" "$FROM_OUTPUT" "$GITHUB_JOB" "$GITHUB_RUN_ID"
      - name: python
        shell: python
        run: print('python-ran')
`, ExecutorConfig{RuntimeEnv: map[string]string{"RUNTIME_WINS": "runtime"}})
	if err != nil {
		t.Fatalf("execute: %v (log %q)", err, result.Log)
	}
	want := "workflow job step runtime build\ncarried-from-path\nsub carried-from-env from-output<<literal build fixture-run\npython-ran\n"
	if result.Log != want || result.Outputs["prepare.value"] != "from-output<<literal" {
		t.Fatalf("log %q, outputs %v", result.Log, result.Outputs)
	}
	if _, err := os.Stat(result.Workspace); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("job workspace survived execution: %v", err)
	}
}

func TestExecutorContinueOnErrorAndConditions(t *testing.T) {
	result, err := executeFixture(t, `on: push
jobs:
  build:
    runs-on: linux
    steps:
      - id: continued
        continue-on-error: true
        run: exit 4
      - if: ${{ steps.continued.outcome == 'failure' && steps.continued.conclusion == 'success' }}
        run: echo continued
      - id: invalid
        if: ${{ fromJSON('invalid') }}
        run: echo must-not-run
      - if: ${{ true }}
        run: echo must-not-run
      - if: ${{ failure() }}
        run: echo after-failure
`, ExecutorConfig{})
	if err == nil || result.Conclusion != ConclusionFailure || result.Log != "continued\nafter-failure\n" {
		t.Fatalf("result %+v, err %v", result, err)
	}
	if !result.Steps[0].ContinuedOnError || result.Steps[0].Conclusion != ConclusionSuccess ||
		result.Steps[2].Conclusion != ConclusionFailure || result.Steps[2].Error != ErrIfExpression.Error() ||
		result.Steps[3].Conclusion != ConclusionSkipped {
		t.Fatalf("step outcomes %+v", result.Steps)
	}
}

func TestExecutorDistinctStepFailures(t *testing.T) {
	cases := []struct {
		name       string
		step       string
		conclusion string
	}{
		{"command not found", "run: gitnest-missing-command-fixture", ConclusionCommandNotFound},
		{"failed command", "run: exit 5", ConclusionFailure},
		{"uses", "uses: actions/checkout@v4", ConclusionUsesUnsupported},
	}
	if _, err := os.Stat("/usr/bin/pwsh"); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat("/opt/microsoft/powershell/7/pwsh"); errors.Is(err, os.ErrNotExist) {
			cases = append(cases, struct {
				name, step, conclusion string
			}{"missing pwsh", "shell: pwsh\n        run: Write-Output hello", ConclusionShellUnavailable})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := executeFixture(t, "on: push\njobs:\n  build:\n    runs-on: linux\n    steps:\n      - "+tc.step, ExecutorConfig{})
			if err == nil || len(result.Steps) != 1 || result.Steps[0].Conclusion != tc.conclusion || result.Conclusion != tc.conclusion {
				t.Fatalf("result %+v, err %v", result, err)
			}
		})
	}
}

func TestExecutorRejectsWorkingDirectoryEscape(t *testing.T) {
	for _, directory := range []string{"../outside", "/tmp", "outside-link"} {
		t.Run(directory, func(t *testing.T) {
			workspace := t.TempDir()
			if err := os.Symlink(t.TempDir(), filepath.Join(workspace, "outside-link")); err != nil {
				t.Fatal(err)
			}
			result, err := executeFixture(t, fmt.Sprintf(`on: push
jobs:
  build:
    runs-on: linux
    steps:
      - working-directory: %q
        run: echo must-not-run
`, directory), ExecutorConfig{Workspace: workspace})
			if err == nil || result.Error != ErrWorkingDirectoryEscape.Error() || result.Log != "" {
				t.Fatalf("result %+v, err %v", result, err)
			}
		})
	}
}

func TestExecutorTimeoutReapsChild(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config ExecutorConfig
		err    error
	}{
		{"step", ExecutorConfig{StepTimeout: 350 * time.Millisecond}, ErrStepTimeout},
		{"job", ExecutorConfig{JobTimeout: 350 * time.Millisecond}, ErrJobTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := executeFixture(t, `on: push
jobs:
  build:
    runs-on: linux
    steps:
      - run: |
          sleep 45 &
          printf '%s\n' "$!"
          wait
`, tc.config)
			if err == nil || result.Conclusion != ConclusionTimeout || result.Error != tc.err.Error() ||
				len(result.Steps) != 1 || result.Steps[0].Conclusion != ConclusionTimeout {
				t.Fatalf("result %+v, err %v", result, err)
			}
			child, err := strconv.Atoi(strings.TrimSpace(result.Log))
			if err != nil {
				t.Fatalf("step did not report the child PID: %q", result.Log)
			}
			if err := syscall.Kill(child, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("timed-out child %d is still present: %v", child, err)
			}
		})
	}
}

func TestExecutorBubblewrapIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := CheckIsolation(ctx); err != nil {
		t.Skipf("Bubblewrap namespaces unavailable: %v", err)
	}
	workspace, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "host-file"), []byte("host fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	definition := testDefinition(t, fmt.Sprintf(`on: push
jobs:
  build:
    runs-on: linux
    steps:
      - run: |
          test ! -r %q
          test "$PWD" = /workspace
          echo isolated
`, filepath.Join(outside, "host-file")))
	result, err := ExecuteJob(ctx, definition, fixtureJob, ExecutorConfig{Workspace: workspace})
	if err != nil || result.Log != "isolated\n" {
		t.Fatalf("result %+v, err %v", result, err)
	}
}

func TestBubblewrapStepEnvironmentUsesPrivateDescriptor(t *testing.T) {
	if _, err := os.Stat(bubblewrap); err != nil {
		t.Skip("Bubblewrap is unavailable")
	}
	const secret = "fixture-secret-in-step-environment"
	cmd, err := isolatedCommand(t.TempDir(), ".", "/usr/bin/bash", []string{"/workspace/fixture.sh"}, map[string]string{"SECRET": secret})
	if err != nil {
		t.Fatal(err)
	}
	defer cmd.ExtraFiles[0].Close()
	options, err := io.ReadAll(cmd.ExtraFiles[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cmd.Args[1:], " "); got != "--args 3 -- /usr/bin/bash /workspace/fixture.sh" {
		t.Fatalf("unexpected sandbox command %q", got)
	}
	if strings.Contains(strings.Join(cmd.Env, " "), secret) || !strings.Contains(string(options), "--setenv\x00SECRET\x00"+secret+"\x00") {
		t.Fatal("the step secret was not confined to the sandbox options descriptor")
	}
}

func TestWorkflowShellValidation(t *testing.T) {
	for _, target := range []string{
		"defaults: {run: {shell: ruby}}\njobs: {build: {runs-on: linux}}",
		"jobs: {build: {runs-on: linux, defaults: {run: {shell: ruby}}}}",
		"jobs: {build: {runs-on: linux, steps: [{run: hello, shell: ruby}]}}",
	} {
		if _, err := workflow.Parse([]byte("on: push\n" + target)); !errors.Is(err, workflow.ErrUnsupportedShell) {
			t.Fatalf("unsupported shell accepted: %v", err)
		}
	}
	testDefinition(t, "on: push\njobs: {build: {runs-on: linux, steps: [{run: hello, shell: pwsh}]}}")
}
