package actions

// This file is the host-side execution boundary for the minimal Actions slice.
// It deliberately has no access to the application's database. A caller gives
// it an already leased scheduler job, an immutable workflow definition, and a
// workspace materializer. The only process environment visible to a step is
// assembled below from workflow values and the small runtime allowlist.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/expr"
	"github.com/go-gitnest/GitNest/internal/actions/scheduler"
	"github.com/go-gitnest/GitNest/internal/actions/workflow"
)

var (
	ErrWorkingDirectoryEscape = errors.New("Actions working directory escapes the job workspace")
	ErrCommandNotFound        = errors.New("Actions command was not found")
	ErrShellUnavailable       = errors.New("Actions shell is unavailable")
	ErrStepTimeout            = errors.New("Actions step timed out")
	ErrJobTimeout             = errors.New("Actions job timed out")
	ErrUsesNotSupported       = errors.New("Actions uses steps are not supported yet")
	ErrIfExpression           = errors.New("Actions if expression failed")
)

const (
	ConclusionSuccess          = "success"
	ConclusionFailure          = "failure"
	ConclusionTimeout          = "timeout"
	ConclusionCancelled        = "cancelled"
	ConclusionSkipped          = "skipped"
	ConclusionCommandNotFound  = "command_not_found"
	ConclusionShellUnavailable = "shell_unavailable"
	ConclusionUsesUnsupported  = "uses_not_supported"
)

// WorkspaceMaterializer creates a fresh workspace for one claimed job. The
// implementation may clone or check out a repository, but the executor never
// receives the repository root or any other host path.
type WorkspaceMaterializer interface {
	Materialize(context.Context, scheduler.Job) (string, error)
}

type WorkspaceMaterializerFunc func(context.Context, scheduler.Job) (string, error)

func (f WorkspaceMaterializerFunc) Materialize(ctx context.Context, job scheduler.Job) (string, error) {
	return f(ctx, job)
}

// StepLogSink is intentionally narrower than the HTTP log service. It lets a
// runner stream masked bytes while the executor remains independent of a
// database connection.
type StepLogSink interface {
	BeginStep(context.Context, string, int, string, string) error
	Write(context.Context, string, int, []byte) error
	EndStep(context.Context, string, int, string) error
}

// ExecutorConfig contains only runner-side inputs. RuntimeEnv is an explicit
// allowlist supplied by the runner and is never merged with os.Environ.
type ExecutorConfig struct {
	WorkspaceRoot string
	Workspace     string
	Materializer  WorkspaceMaterializer
	RuntimeEnv    map[string]string
	Secrets       JobSecretResolution
	ForkNoSecrets bool
	Vars          map[string]string
	Inputs        map[string]any
	Masker        *expr.Masker
	Logs          StepLogSink
	JobTimeout    time.Duration
	StepTimeout   time.Duration
	MaxLogBytes   int64
	KeepWorkspace bool
}

// StepResult is an execution record safe to return to a caller. Outputs are
// masked before they are put in this projection.
type StepResult struct {
	Index            int               `json:"index"`
	ID               string            `json:"id,omitempty"`
	Name             string            `json:"name,omitempty"`
	Outcome          string            `json:"outcome"`
	Conclusion       string            `json:"conclusion"`
	Error            string            `json:"error,omitempty"`
	Outputs          map[string]string `json:"outputs,omitempty"`
	ContinuedOnError bool              `json:"continued_on_error,omitempty"`
}

type ExecutionResult struct {
	JobID      string            `json:"job_id"`
	Conclusion string            `json:"conclusion"`
	Error      string            `json:"error,omitempty"`
	Workspace  string            `json:"-"`
	Steps      []StepResult      `json:"steps"`
	Outputs    map[string]string `json:"outputs"`
	Log        string            `json:"log,omitempty"`
	Truncated  bool              `json:"truncated,omitempty"`
}

type Executor struct {
	Config        ExecutorConfig
	command       func(stepCommand) (*exec.Cmd, error)
	hostWorkspace bool // Used by the executor tests with fixture scripts.
}

func NewExecutor(config ExecutorConfig) *Executor {
	config.MaxLogBytes = logByteLimit(config.MaxLogBytes)
	if config.ForkNoSecrets {
		config.Secrets = JobSecretResolution{}
	}
	if config.Masker == nil {
		config.Masker = expr.NewMasker()
	}
	for _, value := range config.Secrets.Values {
		config.Masker.Register(value)
	}
	return &Executor{Config: config, command: sandboxCommand}
}

// ExecuteJob executes the immutable definition of one job in a separate runner.
func ExecuteJob(ctx context.Context, definition workflow.Definition, job scheduler.Job, config ExecutorConfig) (ExecutionResult, error) {
	return NewExecutor(config).Execute(ctx, definition, job)
}

func (e *Executor) Execute(ctx context.Context, definition workflow.Definition, job scheduler.Job) (ExecutionResult, error) {
	result := ExecutionResult{
		JobID: job.JobID, Conclusion: ConclusionSuccess,
		Steps: make([]StepResult, 0), Outputs: make(map[string]string),
	}
	jobCtx, cancel := context.WithTimeout(ctx, executionTimeout(e.Config.JobTimeout, 0))
	defer cancel()
	if jobCtx.Err() != nil {
		return interruptedJob(ctx, result)
	}
	jobKey := baseJobKey(job.JobID)
	definitionJob, ok := definition.Jobs[jobKey]
	if !ok {
		return failExecution(result, ConclusionFailure, errors.New("job is missing from its workflow definition"))
	}
	if definitionJob.Container != nil || len(definitionJob.Services) != 0 {
		return failExecution(result, ConclusionFailure, errors.New("Actions job and service containers are not supported yet"))
	}
	if definitionJob.TimeoutMinutes > 0 {
		var cancelJob context.CancelFunc
		jobCtx, cancelJob = context.WithTimeout(jobCtx, executionTimeout(e.Config.JobTimeout, definitionJob.TimeoutMinutes))
		defer cancelJob()
	}

	workspace, cleanup, err := e.workspace(jobCtx, job)
	if err != nil {
		if jobCtx.Err() != nil {
			return interruptedJob(ctx, result)
		}
		return failExecution(result, ConclusionFailure, errors.New("could not create Actions job workspace"))
	}
	if cleanup && !e.Config.KeepWorkspace {
		defer os.RemoveAll(workspace)
	}
	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil {
		return failExecution(result, ConclusionFailure, errors.New("could not resolve Actions job workspace"))
	}
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		return failExecution(result, ConclusionFailure, errors.New("could not resolve Actions job workspace"))
	}
	result.Workspace = workspace
	view := "/workspace"
	if e.hostWorkspace {
		view = workspace
	}
	runtimeEnv := map[string]string{
		"PATH": "/usr/bin:/bin", "HOME": view, "TMPDIR": view, "LANG": "C.UTF-8",
		"CI": "true", "GITHUB_ACTIONS": "true", "GIT_CONFIG_GLOBAL": "/dev/null",
	}
	mergeMap(runtimeEnv, e.Config.RuntimeEnv)
	runtimeEnv["GITHUB_WORKSPACE"] = view
	runtimeEnv["GITHUB_JOB"] = jobKey
	runtimeEnv["GITHUB_RUN_ID"] = job.RunID
	runtimeEnv["GITHUB_RUN_ATTEMPT"] = strconv.Itoa(job.Attempt)

	matrix := make(map[string]any)
	if len(job.MatrixPayload) != 0 {
		if err := json.Unmarshal(job.MatrixPayload, &matrix); err != nil {
			return failExecution(result, ConclusionFailure, errors.New("invalid Actions job matrix"))
		}
	}
	state := executionState{
		workspace: workspace, view: view, runtimeEnv: runtimeEnv,
		envUpdates: make(map[string]string), steps: make(map[string]any), matrix: matrix,
	}
	var diagnostic bytes.Buffer
	log := stepLog{sink: e.Config.Logs, jobID: job.ID, diagnostic: &diagnostic, limit: e.Config.MaxLogBytes}

	var firstFailure error
	for index, step := range definitionJob.Steps {
		if jobCtx.Err() != nil {
			break
		}
		log.index = index
		record := StepResult{
			Index: index, ID: logLabel(e.Config.Masker.Mask(step.ID)), Name: logLabel(e.Config.Masker.Mask(step.Name)),
			Outcome: ConclusionSuccess, Conclusion: ConclusionSuccess, Outputs: map[string]string{},
		}
		if log.sink != nil {
			if err := log.sink.BeginStep(jobCtx, job.ID, index, record.ID, record.Name); err != nil {
				if jobCtx.Err() != nil {
					return interruptedJob(ctx, result)
				}
				return failExecution(result, ConclusionFailure, err)
			}
		}
		outcome, outputs, stepErr := e.executeStep(jobCtx, definition.Defaults.Run, definition.Env, definitionJob, step, &state, &log)
		record.Outcome, record.Conclusion = outcome, outcome
		if stepErr != nil {
			record.Error = e.Config.Masker.Mask(stepErr.Error())
			if step.ContinueOnError && jobCtx.Err() == nil {
				record.Conclusion, record.ContinuedOnError = ConclusionSuccess, true
			} else if firstFailure == nil {
				firstFailure = errors.New(record.Error)
				result.Conclusion, result.Error = outcome, record.Error
				state.failed = true
			}
		}
		for key, value := range outputs {
			safeKey, safeValue := e.Config.Masker.Mask(key), e.Config.Masker.Mask(value)
			record.Outputs[safeKey] = safeValue
			if step.ID != "" {
				result.Outputs[record.ID+"."+safeKey] = safeValue
			}
		}
		if step.ID != "" {
			state.steps[step.ID] = map[string]any{"outputs": outputs, "outcome": outcome, "conclusion": record.Conclusion}
		}
		result.Steps = append(result.Steps, record)
		if log.sink != nil {
			finishCtx, finish := context.WithTimeout(context.WithoutCancel(jobCtx), 5*time.Second)
			err := log.sink.EndStep(finishCtx, job.ID, index, record.Conclusion)
			finish()
			if err != nil {
				return failExecution(result, ConclusionFailure, err)
			}
		}
	}
	result.Log, result.Truncated = diagnostic.String(), log.truncated
	if jobCtx.Err() != nil {
		return interruptedJob(ctx, result)
	}
	if definitionJob.ContinueOnError && firstFailure != nil {
		result.Conclusion = ConclusionSuccess
		return result, nil
	}
	return result, firstFailure
}

type executionState struct {
	workspace  string
	view       string
	runtimeEnv map[string]string
	envUpdates map[string]string
	path       []string
	steps      map[string]any
	matrix     map[string]any
	failed     bool
}

func (e *Executor) executeStep(ctx context.Context, defaults workflow.DefaultsRun, workflowEnv map[string]string, job workflow.Job, step workflow.Step, state *executionState, log *stepLog) (string, map[string]string, error) {
	env := make(map[string]string)
	for _, layer := range []map[string]string{workflowEnv, job.Env} {
		if err := expandEnv(layer, env, e.expressionContext(state, env)); err != nil {
			return ConclusionFailure, nil, err
		}
	}
	mergeMap(env, state.envUpdates)
	condition := e.expressionContext(state, env)
	enabled, err := expr.StepEnabled(strings.TrimSpace(step.If), condition)
	if err != nil {
		return ConclusionFailure, nil, ErrIfExpression
	}
	if !enabled {
		return ConclusionSkipped, nil, nil
	}
	if step.Uses != "" {
		return ConclusionUsesUnsupported, nil, ErrUsesNotSupported
	}
	if err := expandEnv(step.Env, env, e.expressionContext(state, env)); err != nil {
		return ConclusionFailure, nil, err
	}
	mergeMap(env, state.runtimeEnv)
	if len(state.path) != 0 {
		env["PATH"] = strings.Join(append(append([]string(nil), state.path...), env["PATH"]), string(os.PathListSeparator))
	}

	dir, err := resolveWorkingDirectory(state.workspace, defaults.WorkingDirectory, job.Defaults.Run.WorkingDirectory, step.WorkingDirectory)
	if err != nil {
		return ConclusionFailure, nil, err
	}
	files, err := createCommandFiles(state.workspace, state.view, env)
	if err != nil {
		return ConclusionFailure, nil, err
	}
	defer files.close()

	shell := firstValue(step.Shell, job.Defaults.Run.Shell, defaults.Shell, "bash")
	stepTimeout := e.Config.StepTimeout
	if stepTimeout <= 0 && step.TimeoutMinutes == 0 {
		stepTimeout = 60 * time.Minute
	}
	stepCtx, cancel := context.WithTimeout(ctx, executionTimeout(stepTimeout, step.TimeoutMinutes))
	defer cancel()
	log.ctx = ctx
	masked := e.Config.Masker.Writer(log)
	err = e.runCommand(stepCtx, shell, step.Run, state.workspace, dir, env, masked)
	if flushErr := masked.Close(); flushErr != nil && err == nil {
		err = flushErr
	}
	if log.err != nil {
		err = log.err
	}
	conclusion := ConclusionSuccess
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		conclusion, err = ConclusionTimeout, ErrJobTimeout
	case errors.Is(ctx.Err(), context.Canceled):
		conclusion, err = ConclusionCancelled, context.Canceled
	case errors.Is(stepCtx.Err(), context.DeadlineExceeded):
		conclusion, err = ConclusionTimeout, ErrStepTimeout
	case errors.Is(err, ErrShellUnavailable):
		conclusion = ConclusionShellUnavailable
	case errors.Is(err, ErrCommandNotFound):
		conclusion = ConclusionCommandNotFound
	case err != nil:
		conclusion = ConclusionFailure
	}

	if ctx.Err() != nil || stepCtx.Err() != nil {
		return conclusion, nil, err
	}
	outputs, outputErr := parseCommandFile(files.output)
	envUpdates, envErr := parseCommandFile(files.env)
	pathUpdates, pathErr := readLines(files.path)
	if errors.Join(outputErr, envErr, pathErr) != nil {
		if err == nil {
			conclusion, err = ConclusionFailure, errors.New("invalid Actions command file")
		}
		return conclusion, nil, err
	}
	mergeMap(state.envUpdates, envUpdates)
	prepend := make([]string, 0, len(pathUpdates))
	for _, path := range pathUpdates {
		rel, relativeErr := filepath.Rel(state.view, path)
		if relativeErr == nil && filepath.IsLocal(rel) && !strings.ContainsRune(path, os.PathListSeparator) {
			prepend = append(prepend, filepath.Join(state.view, rel))
		}
	}
	state.path = append(prepend, state.path...)
	return conclusion, outputs, err
}

func firstValue(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func executionTimeout(configured time.Duration, minutes int) time.Duration {
	limit := time.Duration(workflow.MaxTimeoutMinutes) * time.Minute
	if configured > 0 {
		limit = min(limit, configured)
	}
	if minutes > 0 && minutes <= workflow.MaxTimeoutMinutes {
		limit = min(limit, time.Duration(minutes)*time.Minute)
	}
	return limit
}

func failExecution(result ExecutionResult, conclusion string, err error) (ExecutionResult, error) {
	result.Conclusion, result.Error = conclusion, err.Error()
	return result, err
}

func interruptedJob(parent context.Context, result ExecutionResult) (ExecutionResult, error) {
	if errors.Is(parent.Err(), context.Canceled) {
		return failExecution(result, ConclusionCancelled, context.Canceled)
	}
	return failExecution(result, ConclusionTimeout, ErrJobTimeout)
}

type stepLog struct {
	ctx        context.Context
	sink       StepLogSink
	jobID      string
	index      int
	diagnostic *bytes.Buffer
	limit      int64
	forwarded  int64
	truncated  bool
	err        error
}

func (w *stepLog) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if w.sink != nil {
		n := min(int64(len(p)), max(0, w.limit-w.forwarded))
		for chunk := range slices.Chunk(p[:n], LogChunkBytes) {
			if w.err = w.sink.Write(w.ctx, w.jobID, w.index, chunk); w.err != nil {
				return 0, w.err
			}
		}
		w.forwarded += n
	} else {
		content, truncated := capLog(p, int64(w.diagnostic.Len()), w.limit, w.truncated)
		w.diagnostic.Write(content)
		w.truncated = truncated
	}
	return len(p), nil
}

type stepCommand struct {
	workspace string
	directory string // Relative to workspace.
	script    string // Relative to workspace.
	shell     string
	env       map[string]string
}

func (e *Executor) runCommand(ctx context.Context, shell, source, workspace, directory string, env map[string]string, output io.Writer) error {
	extension := ".sh"
	switch strings.Fields(shell)[0] {
	case "pwsh":
		extension = ".ps1"
	case "python", "python3":
		extension = ".py"
	}
	script, err := os.CreateTemp(workspace, ".gitnest-step-*"+extension)
	if err != nil {
		return errors.New("could not create Actions step script")
	}
	defer os.Remove(script.Name())
	_, writeErr := script.WriteString(source)
	if err := errors.Join(writeErr, script.Close()); err != nil {
		return errors.New("could not write Actions step script")
	}
	cmd, err := e.command(stepCommand{
		workspace: workspace, directory: directory, script: filepath.Base(script.Name()), shell: shell, env: env,
	})
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = output, output
	err = runStepProcess(ctx, cmd)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if exit.ExitCode() == 127 {
			return ErrCommandNotFound
		}
		return fmt.Errorf("Actions step exited with code %d", exit.ExitCode())
	}
	return err
}

func shellCommand(shell, script string) (string, []string, error) {
	if err := workflow.ValidateShell(shell); err != nil {
		return "", nil, ErrShellUnavailable
	}
	fields := strings.Fields(shell)
	executable := fields[0]
	if len(fields) == 1 {
		switch executable {
		case "pwsh":
			return executable, []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-File", script}, nil
		case "python", "python3":
			return executable, []string{script}, nil
		case "bash":
			return executable, []string{"--noprofile", "--norc", "-eo", "pipefail", script}, nil
		default:
			return executable, []string{"-e", script}, nil
		}
	}
	args := make([]string, 0, len(fields))
	hasScript := false
	for _, arg := range fields[1:] {
		hasScript = hasScript || strings.Contains(arg, "{0}")
		args = append(args, strings.ReplaceAll(arg, "{0}", script))
	}
	if !hasScript {
		args = append(args, script)
	}
	return executable, args, nil
}

func (e *Executor) workspace(ctx context.Context, job scheduler.Job) (string, bool, error) {
	if e.Config.Materializer != nil {
		path, err := e.Config.Materializer.Materialize(ctx, job)
		return path, false, err
	}
	if e.Config.Workspace != "" {
		return e.Config.Workspace, false, nil
	}
	root := e.Config.WorkspaceRoot
	if root == "" {
		root = os.TempDir()
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", false, err
	}
	path, err := os.MkdirTemp(root, "gitnest-job-")
	return path, true, err
}

func resolveWorkingDirectory(workspace string, values ...string) (string, error) {
	directory := "."
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			directory = value
		}
	}
	if !filepath.IsLocal(directory) {
		return "", ErrWorkingDirectoryEscape
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return "", errors.New("could not open Actions job workspace")
	}
	defer root.Close()
	info, err := root.Stat(directory)
	if err != nil {
		// Root refuses symlink traversal outside the workspace before touching the target.
		if errors.Is(err, os.ErrNotExist) {
			return "", errors.New("Actions working directory does not exist")
		}
		return "", ErrWorkingDirectoryEscape
	}
	if !info.IsDir() {
		return "", errors.New("Actions working directory is not a directory")
	}
	// Use the same relative path under the runner's workspace mount. Resolve
	// symlinks first so a host-absolute alias cannot reach another mount.
	resolved, err := filepath.EvalSymlinks(filepath.Join(workspace, directory))
	if err != nil {
		return "", ErrWorkingDirectoryEscape
	}
	relative, err := filepath.Rel(workspace, resolved)
	if err != nil || !filepath.IsLocal(relative) {
		return "", ErrWorkingDirectoryEscape
	}
	return relative, nil
}

type commandFiles struct {
	output, env, path *os.File
	dir               string
	all               []*os.File
}

func createCommandFiles(workspace, view string, env map[string]string) (commandFiles, error) {
	dir, err := os.MkdirTemp(workspace, ".gitnest-command-")
	if err != nil {
		return commandFiles{}, errors.New("could not create Actions command files")
	}
	files := commandFiles{dir: dir}
	for _, name := range []string{"GITHUB_OUTPUT", "GITHUB_ENV", "GITHUB_PATH", "GITHUB_STEP_SUMMARY"} {
		file, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			files.close()
			return commandFiles{}, errors.New("could not create Actions command files")
		}
		files.all = append(files.all, file)
		env[name] = filepath.Join(view, filepath.Base(dir), name)
	}
	files.output, files.env, files.path = files.all[0], files.all[1], files.all[2]
	return files, nil
}

func (f commandFiles) close() {
	for _, file := range f.all {
		file.Close()
	}
	os.RemoveAll(f.dir)
}

var expressionPattern = regexp.MustCompile(`(?s)\$\{\{\s*(.*?)\s*\}\}`)

func expandEnv(values, env map[string]string, context expr.Context) error {
	layer := make(map[string]string, len(values))
	for key, value := range values {
		if !validEnvName(key) {
			return errors.New("invalid Actions environment variable name")
		}
		expanded, err := expandExpressionString(value, context)
		if err != nil || strings.ContainsRune(expanded, 0) {
			return errors.New("Actions environment expression failed")
		}
		layer[key] = expanded
	}
	mergeMap(env, layer)
	return nil
}

func validEnvName(key string) bool {
	return key != "" && !strings.ContainsAny(key, "=\x00")
}

func (e *Executor) expressionContext(state *executionState, env map[string]string) expr.Context {
	runtime := state.runtimeEnv
	github := map[string]any{
		"workspace": state.view, "job": runtime["GITHUB_JOB"], "run_id": runtime["GITHUB_RUN_ID"],
		"run_attempt": runtime["GITHUB_RUN_ATTEMPT"], "ref": runtime["GITHUB_REF"], "sha": runtime["GITHUB_SHA"],
		"repository": runtime["GITHUB_REPOSITORY"], "event_name": runtime["GITHUB_EVENT_NAME"],
	}
	status := ConclusionSuccess
	if state.failed {
		status = ConclusionFailure
	}
	return expr.Context{
		GitHub: github, Env: env, Secrets: e.Config.Secrets.Values, AllowedSecrets: e.Config.Secrets.Allowlist,
		Inputs: e.Config.Inputs, Vars: e.Config.Vars, Steps: state.steps, Matrix: state.matrix,
		Job: map[string]any{"status": status}, Runner: map[string]any{"os": "Linux"},
		Workspace: state.workspace, Status: status, Failed: state.failed,
	}
}

func expandExpressionString(source string, context expr.Context) (string, error) {
	if !expressionPattern.MatchString(source) {
		return source, nil
	}
	var firstErr error
	result := expressionPattern.ReplaceAllStringFunc(source, func(match string) string {
		if firstErr != nil {
			return ""
		}
		parts := expressionPattern.FindStringSubmatch(match)
		value, err := expr.Evaluate(parts[1], context)
		if err != nil {
			firstErr = err
			return ""
		}
		if value == nil {
			return ""
		}
		return fmt.Sprint(value)
	})
	return result, firstErr
}

const maxCommandFileBytes = 64 << 10

func readCommandFile(file *os.File) ([]byte, error) {
	// Use the descriptor opened before the step. A replacement symlink or
	// named pipe cannot make the runner read an unexpected file.
	data, err := io.ReadAll(io.NewSectionReader(file, 0, maxCommandFileBytes+1))
	if len(data) > maxCommandFileBytes {
		return nil, errors.New("Actions command file is too large")
	}
	return data, err
}

func parseCommandFile(file *os.File) (map[string]string, error) {
	data, err := readCommandFile(file)
	if err != nil {
		return nil, err
	}
	return parseCommandData(string(data))
}

func parseCommandData(value string) (map[string]string, error) {
	result := map[string]string{}
	lines := strings.Split(strings.ReplaceAll(value, "\r\n", "\n"), "\n")
	for index := 0; index < len(lines); index++ {
		line := lines[index]
		if line == "" {
			continue
		}
		key, item, assignment := strings.Cut(line, "=")
		if key, delimiter, ok := strings.Cut(line, "<<"); ok && (!assignment || len(key) < strings.IndexByte(line, '=')) {
			if !validEnvName(key) || delimiter == "" {
				return nil, errors.New("invalid multiline Actions command value")
			}
			var body []string
			index++
			for ; index < len(lines) && lines[index] != delimiter; index++ {
				body = append(body, lines[index])
			}
			if index == len(lines) {
				return nil, errors.New("unterminated command-file value")
			}
			result[key] = strings.Join(body, "\n")
			continue
		}
		if !assignment || !validEnvName(key) || strings.ContainsRune(item, 0) {
			return nil, errors.New("invalid Actions command-file line")
		}
		result[key] = item
	}
	return result, nil
}

func readLines(file *os.File) ([]string, error) {
	data, err := readCommandFile(file)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	result := make([]string, 0, len(lines))
	for _, line := range lines {
		if line != "" {
			result = append(result, line)
		}
	}
	return result, nil
}

func environmentList(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, key+"="+env[key])
	}
	return result
}

func copyMap(source map[string]string) map[string]string {
	result := make(map[string]string, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}

func mergeMap(target, source map[string]string) {
	for key, value := range source {
		target[key] = value
	}
}

func baseJobKey(value string) string {
	if index := strings.IndexByte(value, '['); index > 0 && strings.HasSuffix(value, "]") {
		return value[:index]
	}
	return value
}
