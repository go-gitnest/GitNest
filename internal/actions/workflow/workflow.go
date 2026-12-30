// Package workflow parses and evaluates the repository workflow format.
//
// Workflow files are repository content and therefore hostile input.  Parsing
// happens in two passes.  The YAML node pass rejects aliases, merge keys, and
// duplicate mapping keys before the typed decoder is allowed to run.  The
// typed decoder then rejects fields this package does not understand.
package workflow

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/gittransport"
	"gopkg.in/yaml.v3"
)

// Schema contains the editor-facing JSON Schema shipped with the parser.
//
//go:embed schema.json
var Schema []byte

const (
	// MaxFileBytes bounds one workflow before YAML parsing starts.
	MaxFileBytes = 1 << 20
	// MaxJobs and MaxStepsPerJob bound the graph stored for one workflow.
	MaxJobs           = 100
	MaxStepsPerJob    = 100
	MaxTimeoutMinutes = 360
	// MaxInputs and MaxSchedules keep dispatch and schedule validation bounded.
	MaxInputs    = 50
	MaxSchedules = 20
	// MaxMatrixJobs bounds the number of materialized jobs in one workflow run.
	// This is deliberately the same order of magnitude as GitHub's matrix cap,
	// while also counting ordinary jobs in the workflow.
	MaxMatrixJobs = 256
	// MaxRepositoryDispatchBytes bounds the JSON body retained on a dispatch.
	MaxRepositoryDispatchBytes = 64 << 10
	// MinimumScheduleInterval is the shortest accepted schedule period.
	MinimumScheduleInterval = 5 * time.Minute
)

var (
	ErrFileTooLarge           = errors.New("workflow file is too large")
	ErrDuplicateKey           = errors.New("workflow contains a duplicate YAML key")
	ErrUnknownKey             = errors.New("workflow contains an unknown key")
	ErrUnsupportedSyntax      = errors.New("workflow contains unsupported YAML syntax")
	ErrInvalidWorkflow        = errors.New("workflow is invalid")
	ErrWorkflowDisabled       = errors.New("workflow is disabled")
	ErrUnknownInput           = errors.New("workflow_dispatch input is unknown")
	ErrInvalidInput           = errors.New("workflow_dispatch input has the wrong type")
	ErrMissingInput           = errors.New("workflow_dispatch input is required")
	ErrPayloadTooLarge        = errors.New("repository_dispatch payload is too large")
	ErrInvalidPayload         = errors.New("repository_dispatch payload must be a JSON object")
	ErrInvalidSchedule        = errors.New("workflow schedule is invalid")
	ErrUnsupportedShell       = errors.New("workflow shell is unsupported")
	ErrUnknownNeed            = errors.New("workflow job needs an unknown job")
	ErrJobCycle               = errors.New("workflow jobs contain a dependency cycle")
	ErrMatrixSecret           = errors.New("workflow matrix may not use the secrets context")
	ErrMatrixInvalid          = errors.New("workflow matrix is invalid")
	ErrMatrixJobLimit         = errors.New("workflow generated job limit exceeded")
	ErrMatrixJobLimitExceeded = ErrMatrixJobLimit
	ErrMatrixSecretSource     = ErrMatrixSecret
)

// Supported shells are intentionally a small, explicit allowlist. pwsh is
// accepted during workflow admission so a runner can report a useful runtime
// conclusion when PowerShell is not installed.
var supportedShells = map[string]bool{
	"bash": true, "sh": true, "python": true, "python3": true, "pwsh": true,
}

// ValidateShell accepts the shell executable forms used by workflow authors.
// A {0} placeholder is retained for compatibility with GitHub's shell syntax.
func ValidateShell(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	fields := strings.Fields(value)
	if !supportedShells[fields[0]] {
		return fmt.Errorf("%w: %q", ErrUnsupportedShell, value)
	}
	return nil
}

var matrixSecretReference = regexp.MustCompile(`(?i)(^|[^a-z0-9_])secrets\s*(?:\.|\[)`)

// Limits can be lowered by an operator or a test while retaining safe
// defaults for ordinary repositories.
type Limits struct {
	MaxFileBytes    int
	MaxJobs         int
	MaxStepsPerJob  int
	MaxInputs       int
	MaxSchedules    int
	MaxMatrixJobs   int
	MaxPayloadBytes int
	MinimumSchedule time.Duration
}

func DefaultLimits() Limits {
	return Limits{MaxFileBytes: MaxFileBytes, MaxJobs: MaxJobs, MaxStepsPerJob: MaxStepsPerJob,
		MaxInputs: MaxInputs, MaxSchedules: MaxSchedules, MaxPayloadBytes: MaxRepositoryDispatchBytes,
		MaxMatrixJobs: MaxMatrixJobs, MinimumSchedule: MinimumScheduleInterval}
}

// Definition is the immutable parsed form of one workflow revision.  Path and
// CommitSHA are populated by discovery, never from a dispatch request.
type Definition struct {
	Name        string            `yaml:"name,omitempty" json:"name,omitempty"`
	RunName     string            `yaml:"run-name,omitempty" json:"run_name,omitempty"`
	On          Triggers          `yaml:"on" json:"on"`
	Jobs        map[string]Job    `yaml:"jobs" json:"jobs"`
	Permissions Permissions       `yaml:"permissions,omitempty" json:"permissions,omitzero"`
	Concurrency Concurrency       `yaml:"concurrency,omitempty" json:"concurrency,omitempty"`
	Env         map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Defaults    Defaults          `yaml:"defaults,omitempty" json:"defaults,omitempty"`
	Strategy    Strategy          `yaml:"strategy,omitempty" json:"strategy,omitempty"`
	Path        string            `json:"path,omitempty"`
	CommitSHA   string            `json:"commit_sha,omitempty"`
	Disabled    bool              `yaml:"disabled,omitempty" json:"disabled,omitempty"`
}

type Permissions map[string]string

func (p *Permissions) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		if node.Tag == "!!null" {
			*p = nil
			return nil
		}
		if node.Value != "read-all" && node.Value != "write-all" {
			return fmt.Errorf("%w: permissions must be read-all, write-all, or a map", ErrInvalidWorkflow)
		}
		*p = Permissions{"*": node.Value}
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("%w: permissions must be a map", ErrInvalidWorkflow)
	}
	result := Permissions{}
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
			return fmt.Errorf("%w: permission %q must be a string", ErrInvalidWorkflow, key.Value)
		}
		if value.Value != "read" && value.Value != "write" && value.Value != "none" {
			return fmt.Errorf("%w: permission %q has unsupported value", ErrInvalidWorkflow, key.Value)
		}
		result[key.Value] = value.Value
	}
	*p = result
	return nil
}

type Concurrency struct {
	Group            string `yaml:"group,omitempty" json:"group,omitempty"`
	CancelInProgress bool   `yaml:"cancel-in-progress,omitempty" json:"cancel_in_progress,omitempty"`
}

type Defaults struct {
	Run DefaultsRun `yaml:"run,omitempty" json:"run,omitempty"`
}

type DefaultsRun struct {
	Shell            string `yaml:"shell,omitempty" json:"shell,omitempty"`
	WorkingDirectory string `yaml:"working-directory,omitempty" json:"working_directory,omitempty"`
}

type Strategy struct {
	FailFast    bool           `yaml:"fail-fast,omitempty" json:"fail_fast,omitempty"`
	MaxParallel int            `yaml:"max-parallel,omitempty" json:"max_parallel,omitempty"`
	Matrix      map[string]any `yaml:"matrix,omitempty" json:"matrix,omitempty"`
}

type Job struct {
	Name            string            `yaml:"name,omitempty" json:"name,omitempty"`
	Needs           StringList        `yaml:"needs,omitempty" json:"needs,omitempty"`
	If              string            `yaml:"if,omitempty" json:"if,omitempty"`
	RunsOn          any               `yaml:"runs-on,omitempty" json:"runs_on,omitempty"`
	Environment     any               `yaml:"environment,omitempty" json:"environment,omitempty"`
	Permissions     Permissions       `yaml:"permissions,omitempty" json:"permissions,omitempty"`
	Concurrency     Concurrency       `yaml:"concurrency,omitempty" json:"concurrency,omitempty"`
	Env             map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Defaults        Defaults          `yaml:"defaults,omitempty" json:"defaults,omitempty"`
	Strategy        Strategy          `yaml:"strategy,omitempty" json:"strategy,omitempty"`
	TimeoutMinutes  int               `yaml:"timeout-minutes,omitempty" json:"timeout_minutes,omitempty"`
	ContinueOnError bool              `yaml:"continue-on-error,omitempty" json:"continue_on_error,omitempty"`
	Container       any               `yaml:"container,omitempty" json:"container,omitempty"`
	Services        map[string]any    `yaml:"services,omitempty" json:"services,omitempty"`
	Outputs         map[string]string `yaml:"outputs,omitempty" json:"outputs,omitempty"`
	Steps           []Step            `yaml:"steps,omitempty" json:"steps,omitempty"`
}

type Step struct {
	Name             string            `yaml:"name,omitempty" json:"name,omitempty"`
	ID               string            `yaml:"id,omitempty" json:"id,omitempty"`
	If               string            `yaml:"if,omitempty" json:"if,omitempty"`
	Uses             string            `yaml:"uses,omitempty" json:"uses,omitempty"`
	Run              string            `yaml:"run,omitempty" json:"run,omitempty"`
	With             map[string]any    `yaml:"with,omitempty" json:"with,omitempty"`
	Env              map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	ContinueOnError  bool              `yaml:"continue-on-error,omitempty" json:"continue_on_error,omitempty"`
	TimeoutMinutes   int               `yaml:"timeout-minutes,omitempty" json:"timeout_minutes,omitempty"`
	Shell            string            `yaml:"shell,omitempty" json:"shell,omitempty"`
	WorkingDirectory string            `yaml:"working-directory,omitempty" json:"working_directory,omitempty"`
}

// UnmarshalYAML keeps step validation close to the representation.  A step is
// either a shell command or an action invocation, and accepting both would
// leave execution order and output semantics ambiguous.
func (s *Step) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("%w: a step must be a mapping", ErrInvalidWorkflow)
	}
	if err := strictDecodeNode(node, (*stepAlias)(s)); err != nil {
		return err
	}
	if s.Run == "" && s.Uses == "" {
		return fmt.Errorf("%w: a step needs run or uses", ErrInvalidWorkflow)
	}
	if s.Run != "" && s.Uses != "" {
		return fmt.Errorf("%w: a step cannot contain both run and uses", ErrInvalidWorkflow)
	}
	return nil
}

type stepAlias Step

// Triggers is the normalized form of the YAML `on` key.
type Triggers struct {
	Push               *PushTrigger               `json:"push,omitempty"`
	PullRequest        *PullRequestTrigger        `json:"pull_request,omitempty"`
	WorkflowDispatch   *WorkflowDispatchTrigger   `json:"workflow_dispatch,omitempty"`
	RepositoryDispatch *RepositoryDispatchTrigger `json:"repository_dispatch,omitempty"`
	Schedule           []Schedule                 `json:"schedule,omitempty"`
	Release            *ReleaseTrigger            `json:"release,omitempty"`
	Tag                *TagTrigger                `json:"tag,omitempty"`
}

type PushTrigger struct {
	Branches       StringList `yaml:"branches,omitempty" json:"branches,omitempty"`
	BranchesIgnore StringList `yaml:"branches-ignore,omitempty" json:"branches_ignore,omitempty"`
	Tags           StringList `yaml:"tags,omitempty" json:"tags,omitempty"`
	TagsIgnore     StringList `yaml:"tags-ignore,omitempty" json:"tags_ignore,omitempty"`
	Paths          StringList `yaml:"paths,omitempty" json:"paths,omitempty"`
	PathsIgnore    StringList `yaml:"paths-ignore,omitempty" json:"paths_ignore,omitempty"`
}

type PullRequestTrigger struct {
	Types          StringList `yaml:"types,omitempty" json:"types,omitempty"`
	Branches       StringList `yaml:"branches,omitempty" json:"branches,omitempty"`
	BranchesIgnore StringList `yaml:"branches-ignore,omitempty" json:"branches_ignore,omitempty"`
	Paths          StringList `yaml:"paths,omitempty" json:"paths,omitempty"`
	PathsIgnore    StringList `yaml:"paths-ignore,omitempty" json:"paths_ignore,omitempty"`
}

type WorkflowDispatchTrigger struct {
	Inputs map[string]Input `yaml:"inputs,omitempty" json:"inputs,omitempty"`
}

type RepositoryDispatchTrigger struct {
	Types StringList `yaml:"types,omitempty" json:"types,omitempty"`
}

type ReleaseTrigger struct {
	Types StringList `yaml:"types,omitempty" json:"types,omitempty"`
}

type TagTrigger struct {
	Tags       StringList `yaml:"tags,omitempty" json:"tags,omitempty"`
	TagsIgnore StringList `yaml:"tags-ignore,omitempty" json:"tags_ignore,omitempty"`
}

type Schedule struct {
	Cron string `yaml:"cron" json:"cron"`
}

type Input struct {
	Description string   `yaml:"description,omitempty" json:"description,omitempty"`
	Required    bool     `yaml:"required,omitempty" json:"required,omitempty"`
	Default     any      `yaml:"default,omitempty" json:"default,omitempty"`
	Type        string   `yaml:"type,omitempty" json:"type,omitempty"`
	Options     []string `yaml:"options,omitempty" json:"options,omitempty"`
}

// StringList accepts GitHub's shorthand of one string as well as its normal
// sequence form, for fields such as needs, branches, and event types.
type StringList []string

func (s *StringList) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		if node.Tag == "!!null" {
			*s = nil
			return nil
		}
		if node.Tag != "!!str" {
			return fmt.Errorf("%w: expected a string or list of strings", ErrInvalidWorkflow)
		}
		*s = StringList{node.Value}
		return nil
	}
	if node.Kind != yaml.SequenceNode {
		return fmt.Errorf("%w: expected a string or list of strings", ErrInvalidWorkflow)
	}
	result := make(StringList, 0, len(node.Content))
	for _, item := range node.Content {
		if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
			return fmt.Errorf("%w: list values must be strings", ErrInvalidWorkflow)
		}
		result = append(result, item.Value)
	}
	*s = result
	return nil
}

// Event is the input to trigger evaluation. ChangedPaths are repository paths
// relative to the root. Ref names the triggering ref. A pull request can
// supply BaseRef separately because branch filters match the target branch.
type Event struct {
	Name             string
	ID               string
	RepositoryID     string
	ActorID          string
	Ref              string
	BaseRef          string
	Before           string
	After            string
	ChangedPaths     []string
	Action           string
	EventType        string
	HeadRepositoryID string
	BaseRepositoryID string
	IsFork           bool
	Inputs           map[string]any
	Payload          []byte
}

const (
	EventPush               = "push"
	EventPullRequest        = "pull_request"
	EventWorkflowDispatch   = "workflow_dispatch"
	EventRepositoryDispatch = "repository_dispatch"
	EventSchedule           = "schedule"
	EventRelease            = "release"
	EventTag                = "tag"
)

// Parse parses one workflow with the default limits.
func Parse(data []byte) (Definition, error) { return ParseWithLimits(data, DefaultLimits()) }

// ParseWithLimits parses a workflow and applies all count and size limits
// before returning a Definition.
func ParseWithLimits(data []byte, limits Limits) (Definition, error) {
	if limits.MaxFileBytes <= 0 {
		limits.MaxFileBytes = MaxFileBytes
	}
	if limits.MaxJobs <= 0 {
		limits.MaxJobs = MaxJobs
	}
	if limits.MaxStepsPerJob <= 0 {
		limits.MaxStepsPerJob = MaxStepsPerJob
	}
	if limits.MaxInputs <= 0 {
		limits.MaxInputs = MaxInputs
	}
	if limits.MaxSchedules <= 0 {
		limits.MaxSchedules = MaxSchedules
	}
	if limits.MaxMatrixJobs <= 0 {
		limits.MaxMatrixJobs = MaxMatrixJobs
	}
	if limits.MaxPayloadBytes <= 0 {
		limits.MaxPayloadBytes = MaxRepositoryDispatchBytes
	}
	if limits.MinimumSchedule <= 0 {
		limits.MinimumSchedule = MinimumScheduleInterval
	}
	if len(data) > limits.MaxFileBytes {
		return Definition{}, fmt.Errorf("%w: %d bytes exceeds %d", ErrFileTooLarge, len(data), limits.MaxFileBytes)
	}
	var node yaml.Node
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	if err := decoder.Decode(&node); err != nil {
		return Definition{}, fmt.Errorf("%w: %v", ErrInvalidWorkflow, err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return Definition{}, fmt.Errorf("%w: multiple YAML documents are not accepted", ErrUnsupportedSyntax)
		}
		return Definition{}, fmt.Errorf("%w: %v", ErrInvalidWorkflow, err)
	}
	if err := validateNode(&node); err != nil {
		return Definition{}, err
	}
	if node.Kind != yaml.DocumentNode || len(node.Content) != 1 || node.Content[0].Kind != yaml.MappingNode {
		return Definition{}, fmt.Errorf("%w: workflow must be one mapping document", ErrInvalidWorkflow)
	}
	if err := validateTopLevel(node.Content[0]); err != nil {
		return Definition{}, err
	}
	var definition Definition
	strict := yaml.NewDecoder(strings.NewReader(string(data)))
	strict.KnownFields(true)
	if err := strict.Decode(&definition); err != nil {
		return Definition{}, fmt.Errorf("%w: %v", ErrInvalidWorkflow, err)
	}
	if definition.Jobs == nil || len(definition.Jobs) == 0 {
		return Definition{}, fmt.Errorf("%w: jobs must contain at least one job", ErrInvalidWorkflow)
	}
	if len(definition.Jobs) > limits.MaxJobs {
		return Definition{}, fmt.Errorf("%w: workflow has %d jobs, limit is %d", ErrInvalidWorkflow, len(definition.Jobs), limits.MaxJobs)
	}
	for id, job := range definition.Jobs {
		if !validIdentifier(id) {
			return Definition{}, fmt.Errorf("%w: invalid job id %q", ErrInvalidWorkflow, id)
		}
		if len(job.Steps) > limits.MaxStepsPerJob {
			return Definition{}, fmt.Errorf("%w: job %q has %d steps, limit is %d", ErrInvalidWorkflow, id, len(job.Steps), limits.MaxStepsPerJob)
		}
		if job.RunsOn == nil && len(job.Steps) > 0 {
			return Definition{}, fmt.Errorf("%w: job %q has no runs-on", ErrInvalidWorkflow, id)
		}
		if err := ValidateMatrix(job.Strategy.Matrix); err != nil {
			return Definition{}, fmt.Errorf("%w in job %q", err, id)
		}
		if err := ValidateShell(job.Defaults.Run.Shell); err != nil {
			return Definition{}, fmt.Errorf("%w in job %q: %v", err, id, err)
		}
		if job.TimeoutMinutes < 0 || job.TimeoutMinutes > MaxTimeoutMinutes {
			return Definition{}, fmt.Errorf("%w: invalid timeout-minutes in job %q", ErrInvalidWorkflow, id)
		}
		for index, step := range job.Steps {
			if err := ValidateShell(step.Shell); err != nil {
				return Definition{}, fmt.Errorf("%w in job %q step %d: %v", err, id, index+1, err)
			}
			if step.TimeoutMinutes < 0 || step.TimeoutMinutes > MaxTimeoutMinutes {
				return Definition{}, fmt.Errorf("%w: invalid timeout-minutes in job %q step %d", ErrInvalidWorkflow, id, index+1)
			}
		}
	}
	if err := ValidateShell(definition.Defaults.Run.Shell); err != nil {
		return Definition{}, err
	}
	if err := validateJobGraph(definition.Jobs); err != nil {
		return Definition{}, err
	}
	if definition.On.WorkflowDispatch != nil && len(definition.On.WorkflowDispatch.Inputs) > limits.MaxInputs {
		return Definition{}, fmt.Errorf("%w: workflow has too many dispatch inputs", ErrInvalidWorkflow)
	}
	if definition.On.WorkflowDispatch != nil {
		for name, input := range definition.On.WorkflowDispatch.Inputs {
			typ := input.Type
			if typ == "" {
				typ = "string"
			}
			if typ != "string" && typ != "boolean" && typ != "choice" && typ != "environment" {
				return Definition{}, fmt.Errorf("%w: input %q has unsupported type %q", ErrInvalidWorkflow, name, typ)
			}
			if typ == "choice" && len(input.Options) == 0 {
				return Definition{}, fmt.Errorf("%w: choice input %q needs options", ErrInvalidWorkflow, name)
			}
		}
	}
	if len(definition.On.Schedule) > limits.MaxSchedules {
		return Definition{}, fmt.Errorf("%w: workflow has too many schedules", ErrInvalidWorkflow)
	}
	for _, schedule := range definition.On.Schedule {
		if err := ValidateCron(schedule.Cron, limits.MinimumSchedule); err != nil {
			return Definition{}, err
		}
	}
	return definition, nil
}

func containsMatrixSecret(value any) bool {
	switch value := value.(type) {
	case string:
		return matrixSecretReference.MatchString(value)
	case map[string]any:
		for key, item := range value {
			if containsMatrixSecret(key) || containsMatrixSecret(item) {
				return true
			}
		}
	case []any:
		for _, item := range value {
			if containsMatrixSecret(item) {
				return true
			}
		}
	}
	return false
}

// ValidateMatrix rejects secret-derived values at workflow admission. The
// scheduler performs the full Cartesian expansion after this structural check.
func ValidateMatrix(matrix map[string]any) error {
	if containsMatrixSecret(matrix) {
		return ErrMatrixSecret
	}
	for key, value := range matrix {
		if key == "include" || key == "exclude" {
			if value == nil {
				continue
			}
			rv := reflect.ValueOf(value)
			if !rv.IsValid() || (rv.Kind() != reflect.Array && rv.Kind() != reflect.Slice) {
				return fmt.Errorf("%w: matrix %s must be an array", ErrMatrixInvalid, key)
			}
			for index := 0; index < rv.Len(); index++ {
				item := rv.Index(index)
				for item.IsValid() && (item.Kind() == reflect.Interface || item.Kind() == reflect.Pointer) {
					if item.IsNil() {
						break
					}
					item = item.Elem()
				}
				if item.Kind() != reflect.Map || item.Type().Key().Kind() != reflect.String {
					return fmt.Errorf("%w: matrix %s item %d must be an object", ErrMatrixInvalid, key, index)
				}
			}
			continue
		}
		rv := reflect.ValueOf(value)
		if !rv.IsValid() || (rv.Kind() != reflect.Array && rv.Kind() != reflect.Slice) || rv.Len() == 0 {
			return fmt.Errorf("%w: matrix key %q must contain a non-empty array", ErrMatrixInvalid, key)
		}
	}
	return nil
}

// validateJobGraph runs during workflow parsing so an invalid dependency graph
// cannot be persisted and later become a scheduler decision.  The traversal is
// deterministic to keep the reported job stable across map iterations.
func validateJobGraph(jobs map[string]Job) error {
	ids := make([]string, 0, len(jobs))
	for id := range jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		for _, need := range jobs[id].Needs {
			if _, ok := jobs[need]; !ok {
				return fmt.Errorf("%w: job %q needs %q", ErrUnknownNeed, id, need)
			}
		}
	}
	const (
		unseen = 0
		active = 1
		done   = 2
	)
	marks := make(map[string]int, len(jobs))
	var visit func(string) error
	visit = func(id string) error {
		switch marks[id] {
		case active:
			return fmt.Errorf("%w at job %q", ErrJobCycle, id)
		case done:
			return nil
		}
		marks[id] = active
		needs := append([]string(nil), jobs[id].Needs...)
		sort.Strings(needs)
		for _, need := range needs {
			if err := visit(need); err != nil {
				return err
			}
		}
		marks[id] = done
		return nil
	}
	for _, id := range ids {
		if err := visit(id); err != nil {
			return err
		}
	}
	return nil
}

// ValidateJobGraph validates the needs DAG independently of YAML parsing. It
// is used by the scheduler when a definition came from durable JSON rather
// than directly from a workflow file.
func ValidateJobGraph(jobs map[string]Job) error { return validateJobGraph(jobs) }

func ParseReader(r io.Reader) (Definition, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxFileBytes+1))
	if err != nil {
		return Definition{}, err
	}
	return Parse(data)
}

func (d Definition) MarshalJSON() ([]byte, error) {
	type alias Definition
	return json.Marshal(alias(d))
}

func validIdentifier(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if !(r == '-' || r == '_' || r == '.' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func validateTopLevel(node *yaml.Node) error {
	allowed := map[string]bool{"name": true, "run-name": true, "on": true, "jobs": true, "permissions": true, "concurrency": true, "env": true, "defaults": true, "strategy": true, "disabled": true}
	for i := 0; i < len(node.Content); i += 2 {
		key := node.Content[i]
		if !allowed[key.Value] {
			return fmt.Errorf("%w: top-level key %q", ErrUnknownKey, key.Value)
		}
	}
	return nil
}

func validateNode(node *yaml.Node) error {
	if node == nil {
		return fmt.Errorf("%w: empty YAML document", ErrInvalidWorkflow)
	}
	if node.Kind == yaml.DocumentNode {
		for _, child := range node.Content {
			if err := validateNode(child); err != nil {
				return err
			}
		}
		return nil
	}
	if node.Kind == yaml.AliasNode || (strings.HasPrefix(node.Tag, "!") && !strings.HasPrefix(node.Tag, "!!")) || node.Tag == "!!binary" || node.Tag == "!!timestamp" {
		return fmt.Errorf("%w: aliases, custom tags, binary, and timestamps are not accepted", ErrUnsupportedSyntax)
	}
	if node.Kind == yaml.MappingNode {
		seen := map[string]struct{}{}
		for i := 0; i < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind != yaml.ScalarNode {
				return fmt.Errorf("%w: mapping keys must be scalars", ErrUnsupportedSyntax)
			}
			if key.Value == "<<" {
				return fmt.Errorf("%w: YAML merge keys are not accepted", ErrUnsupportedSyntax)
			}
			if _, ok := seen[key.Value]; ok {
				return fmt.Errorf("%w: %q", ErrDuplicateKey, key.Value)
			}
			seen[key.Value] = struct{}{}
			if err := validateNode(node.Content[i+1]); err != nil {
				return err
			}
		}
	}
	for _, child := range node.Content {
		if err := validateNode(child); err != nil {
			return err
		}
	}
	return nil
}

// UnmarshalYAML handles the three valid YAML shapes of `on`.
func (t *Triggers) UnmarshalYAML(node *yaml.Node) error {
	*t = Triggers{}
	add := func(name string, value *yaml.Node) error {
		switch name {
		case EventPush:
			var v PushTrigger
			if err := decodeTriggerMap(value, &v, map[string]bool{"branches": true, "branches-ignore": true, "tags": true, "tags-ignore": true, "paths": true, "paths-ignore": true}); err != nil {
				return err
			}
			t.Push = &v
		case EventPullRequest:
			var v PullRequestTrigger
			if err := decodeTriggerMap(value, &v, map[string]bool{"types": true, "branches": true, "branches-ignore": true, "paths": true, "paths-ignore": true}); err != nil {
				return err
			}
			t.PullRequest = &v
		case EventWorkflowDispatch:
			var v WorkflowDispatchTrigger
			if value.Kind != yaml.ScalarNode || value.Tag != "!!null" {
				if err := strictDecodeNode(value, &v); err != nil {
					return err
				}
			}
			if v.Inputs == nil {
				v.Inputs = map[string]Input{}
			}
			t.WorkflowDispatch = &v
		case EventRepositoryDispatch:
			var v RepositoryDispatchTrigger
			if value.Kind != yaml.ScalarNode || value.Tag != "!!null" {
				if err := strictDecodeNode(value, &v); err != nil {
					return err
				}
			}
			t.RepositoryDispatch = &v
		case EventSchedule:
			if value.Kind != yaml.SequenceNode {
				return fmt.Errorf("%w: schedule must be a sequence", ErrInvalidSchedule)
			}
			for _, item := range value.Content {
				var schedule Schedule
				if err := strictDecodeNode(item, &schedule); err != nil {
					return err
				}
				if strings.TrimSpace(schedule.Cron) == "" {
					return fmt.Errorf("%w: cron is required", ErrInvalidSchedule)
				}
				t.Schedule = append(t.Schedule, schedule)
			}
		case EventRelease:
			var v ReleaseTrigger
			if value.Kind != yaml.ScalarNode || value.Tag != "!!null" {
				if err := strictDecodeNode(value, &v); err != nil {
					return err
				}
			}
			t.Release = &v
		case EventTag:
			var v TagTrigger
			if err := decodeTriggerMap(value, &v, map[string]bool{"tags": true, "tags-ignore": true}); err != nil {
				return err
			}
			t.Tag = &v
		default:
			return fmt.Errorf("%w: trigger %q", ErrUnknownKey, name)
		}
		return nil
	}
	if node.Kind == yaml.ScalarNode {
		if node.Tag == "!!null" {
			return nil
		}
		return add(node.Value, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: ""})
	}
	if node.Kind == yaml.SequenceNode {
		for _, item := range node.Content {
			if item.Kind != yaml.ScalarNode {
				return fmt.Errorf("%w: trigger list items must be names", ErrInvalidWorkflow)
			}
			if err := add(item.Value, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: ""}); err != nil {
				return err
			}
		}
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("%w: on must be a trigger name, list, or map", ErrInvalidWorkflow)
	}
	for i := 0; i < len(node.Content); i += 2 {
		if err := add(node.Content[i].Value, node.Content[i+1]); err != nil {
			return err
		}
	}
	return nil
}

func strictDecodeNode(node *yaml.Node, target any) error {
	data, err := yaml.Marshal(node)
	if err != nil {
		return err
	}
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidWorkflow, err)
	}
	return nil
}

func decodeTriggerMap(node *yaml.Node, target any, allowed map[string]bool) error {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("%w: trigger configuration must be a map", ErrInvalidWorkflow)
	}
	for i := 0; i < len(node.Content); i += 2 {
		if !allowed[node.Content[i].Value] {
			return fmt.Errorf("%w: trigger key %q", ErrUnknownKey, node.Content[i].Value)
		}
	}
	return strictDecodeNode(node, target)
}

// ValidateCron checks the five-field UTC cron form and rejects schedules that
// can fire more often than the instance minimum.  Scheduling itself is owned
// by a later workstream, but storing an invalid or unsafe schedule is not.
func ValidateCron(value string, minimum time.Duration) error {
	fields := strings.Fields(value)
	if len(fields) != 5 || strings.HasPrefix(value, "@") {
		return fmt.Errorf("%w: %q must have five UTC fields", ErrInvalidSchedule, value)
	}
	if minimum <= 0 {
		minimum = MinimumScheduleInterval
	}
	minute := fields[0]
	if minute == "*" {
		return fmt.Errorf("%w: schedule interval is shorter than %s", ErrInvalidSchedule, minimum)
	}
	if strings.HasPrefix(minute, "*/") {
		n, err := strconv.Atoi(strings.TrimPrefix(minute, "*/"))
		if err != nil || n <= 0 {
			return fmt.Errorf("%w: invalid minute field", ErrInvalidSchedule)
		}
		if time.Duration(n)*time.Minute < minimum {
			return fmt.Errorf("%w: schedule interval is shorter than %s", ErrInvalidSchedule, minimum)
		}
	}
	for _, field := range fields {
		if !cronField.MatchString(field) {
			return fmt.Errorf("%w: invalid cron field %q", ErrInvalidSchedule, field)
		}
	}
	return nil
}

var cronField = regexp.MustCompile(`^[0-9*/?,\-]+$`)

// ValidateDispatchInputs validates and normalizes a workflow_dispatch body.
// The returned map contains defaults for omitted inputs.
func (d Definition) ValidateDispatchInputs(values map[string]any) (map[string]any, error) {
	if d.On.WorkflowDispatch == nil {
		return nil, fmt.Errorf("%w: workflow has no workflow_dispatch trigger", ErrInvalidInput)
	}
	result := make(map[string]any, len(d.On.WorkflowDispatch.Inputs))
	for name, value := range values {
		if _, ok := d.On.WorkflowDispatch.Inputs[name]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrUnknownInput, name)
		}
		result[name] = value
	}
	for name, spec := range d.On.WorkflowDispatch.Inputs {
		value, ok := result[name]
		if !ok {
			if spec.Default != nil {
				value = spec.Default
				ok = true
			} else if spec.Required {
				return nil, fmt.Errorf("%w: %s", ErrMissingInput, name)
			}
		}
		if !ok {
			continue
		}
		normalized, err := normalizeInput(spec, value)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrInvalidInput, name, err)
		}
		result[name] = normalized
	}
	return result, nil
}

func normalizeInput(spec Input, value any) (any, error) {
	typ := spec.Type
	if typ == "" {
		typ = "string"
	}
	switch typ {
	case "string", "environment":
		if s, ok := value.(string); ok {
			return s, nil
		}
		return nil, errors.New("expected a string")
	case "boolean":
		switch v := value.(type) {
		case bool:
			return v, nil
		case string:
			parsed, err := strconv.ParseBool(v)
			if err == nil {
				return parsed, nil
			}
		}
		return nil, errors.New("expected true or false")
	case "choice":
		s, ok := value.(string)
		if !ok {
			return nil, errors.New("expected a choice string")
		}
		for _, option := range spec.Options {
			if option == s {
				return s, nil
			}
		}
		return nil, errors.New("value is not one of the declared options")
	default:
		return nil, fmt.Errorf("unsupported input type %q", typ)
	}
}

func (t Triggers) Has(name string) bool {
	switch name {
	case EventPush:
		return t.Push != nil
	case EventPullRequest:
		return t.PullRequest != nil
	case EventWorkflowDispatch:
		return t.WorkflowDispatch != nil
	case EventRepositoryDispatch:
		return t.RepositoryDispatch != nil
	case EventSchedule:
		return len(t.Schedule) > 0
	case EventRelease:
		return t.Release != nil
	case EventTag:
		return t.Tag != nil
	default:
		return false
	}
}

// Matches applies the branch, tag, path, and event-type filters for an event.
func (t Triggers) Matches(event Event) bool {
	switch event.Name {
	case EventPush:
		trigger := t.Push
		if strings.HasPrefix(event.Ref, "refs/tags/") {
			name := strings.TrimPrefix(event.Ref, "refs/tags/")
			if t.Tag != nil && (event.Before == "" || gittransport.IsZeroObjectID(event.Before)) &&
				matchRef(name, t.Tag.Tags, t.Tag.TagsIgnore) {
				return true
			}
			if trigger == nil {
				return false
			}
			if len(trigger.Tags) == 0 && len(trigger.TagsIgnore) == 0 && (len(trigger.Branches) > 0 || len(trigger.BranchesIgnore) > 0) {
				return false
			}
			return matchRef(name, trigger.Tags, trigger.TagsIgnore)
		}
		if trigger == nil {
			return false
		}
		if len(trigger.Tags) > 0 || len(trigger.TagsIgnore) > 0 {
			if len(trigger.Branches) == 0 && len(trigger.BranchesIgnore) == 0 {
				return false
			}
		}
		name := strings.TrimPrefix(strings.TrimPrefix(event.Ref, "refs/heads/"), "refs/tags/")
		return matchRef(name, trigger.Branches, trigger.BranchesIgnore) && matchPaths(event.ChangedPaths, trigger.Paths, trigger.PathsIgnore)
	case EventPullRequest:
		if t.PullRequest == nil {
			return false
		}
		trigger := t.PullRequest
		if len(trigger.Types) > 0 && !contains(trigger.Types, event.Action) {
			return false
		}
		ref := event.BaseRef
		if ref == "" {
			ref = event.Ref
		}
		name := strings.TrimPrefix(ref, "refs/heads/")
		return matchRef(name, trigger.Branches, trigger.BranchesIgnore) && matchPaths(event.ChangedPaths, trigger.Paths, trigger.PathsIgnore)
	case EventWorkflowDispatch:
		return t.WorkflowDispatch != nil
	case EventRepositoryDispatch:
		if t.RepositoryDispatch == nil {
			return false
		}
		return len(t.RepositoryDispatch.Types) == 0 || contains(t.RepositoryDispatch.Types, event.EventType)
	case EventSchedule:
		return len(t.Schedule) > 0
	case EventRelease:
		if t.Release == nil {
			return false
		}
		return len(t.Release.Types) == 0 || contains(t.Release.Types, event.Action)
	case EventTag:
		if t.Tag == nil {
			return false
		}
		return matchRef(strings.TrimPrefix(event.Ref, "refs/tags/"), t.Tag.Tags, t.Tag.TagsIgnore)
	default:
		return false
	}
}

// HasPathFilters reports whether matching this event can require a Git diff.
func (t Triggers) HasPathFilters(event Event) bool {
	switch event.Name {
	case EventPush:
		return !strings.HasPrefix(event.Ref, "refs/tags/") && t.Push != nil &&
			len(t.Push.Paths)+len(t.Push.PathsIgnore) != 0
	case EventPullRequest:
		return t.PullRequest != nil && len(t.PullRequest.Paths)+len(t.PullRequest.PathsIgnore) != 0
	default:
		return false
	}
}

func contains(values StringList, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func matchRef(value string, positive, negative StringList) bool {
	positivePatterns := make(StringList, 0, len(positive))
	exclusions := make(StringList, 0, len(negative))
	for _, pattern := range positive {
		if strings.HasPrefix(pattern, "!") {
			exclusions = append(exclusions, strings.TrimPrefix(pattern, "!"))
			continue
		}
		positivePatterns = append(positivePatterns, pattern)
	}
	if len(positivePatterns) > 0 {
		matched := false
		for _, pattern := range positivePatterns {
			if globMatch(pattern, value) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, pattern := range negative {
		exclusions = append(exclusions, pattern)
	}
	for _, pattern := range exclusions {
		if globMatch(pattern, value) {
			return false
		}
	}
	return true
}

func matchPaths(paths []string, positive, negative StringList) bool {
	if len(paths) == 0 {
		return len(positive)+len(negative) == 0
	}
	positivePatterns := make(StringList, 0, len(positive))
	exclusions := make(StringList, 0, len(negative))
	for _, pattern := range positive {
		if strings.HasPrefix(pattern, "!") {
			exclusions = append(exclusions, strings.TrimPrefix(pattern, "!"))
			continue
		}
		positivePatterns = append(positivePatterns, pattern)
	}
	if len(positivePatterns) > 0 {
		matched := false
		for _, path := range paths {
			for _, pattern := range positivePatterns {
				if globMatch(pattern, path) {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, pattern := range negative {
		exclusions = append(exclusions, pattern)
	}
	if len(exclusions) > 0 {
		allIgnored := true
		for _, path := range paths {
			ignored := false
			for _, pattern := range exclusions {
				if globMatch(pattern, path) {
					ignored = true
					break
				}
			}
			if !ignored {
				allIgnored = false
				break
			}
		}
		if allIgnored {
			return false
		}
	}
	return true
}

func globMatch(pattern, value string) bool {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				i++
				b.WriteString(".*")
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '[':
			j := strings.IndexByte(pattern[i+1:], ']')
			if j < 0 {
				b.WriteString(`\\[`)
			} else {
				b.WriteString("[")
				b.WriteString(pattern[i+1 : i+1+j])
				b.WriteString("]")
				i += j + 1
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(pattern[i])))
		}
	}
	b.WriteString("$")
	matched, _ := regexp.MatchString(b.String(), value)
	return matched
}

// FileDiscovery reads workflow content from the triggering ref.  It resolves
// the ref first, so the stored definition always carries a full commit SHA.
type FileDiscovery struct {
	Content ContentReader
	Limits  Limits
}

type ContentReader interface {
	ResolveCommit(context.Context, string, string) (string, error)
	ListTree(context.Context, string, string, string) ([]gittransport.Entry, error)
	ReadFile(context.Context, string, string, string) (gittransport.File, error)
}

func (d FileDiscovery) Discover(ctx context.Context, storageID, revision string) ([]Definition, error) {
	if d.Content == nil {
		return nil, errors.New("workflow discovery needs a content reader")
	}
	commit, err := d.Content.ResolveCommit(ctx, storageID, revision)
	if err != nil {
		return nil, err
	}
	entries, err := d.Content.ListTree(ctx, storageID, commit, ".github/workflows")
	if err != nil {
		if errors.Is(err, gittransport.ErrNotFound) {
			return []Definition{}, nil
		}
		return nil, err
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		path := entry.Path
		if path == "" {
			path = ".github/workflows/" + entry.Name
		}
		if entry.Type == "file" && (strings.HasSuffix(path, ".yml") || strings.HasSuffix(path, ".yaml")) {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	definitions := make([]Definition, 0, len(paths))
	var failures error
	for _, path := range paths {
		file, err := d.Content.ReadFile(ctx, storageID, commit, path)
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("read workflow %s: %w", path, err))
			continue
		}
		limits := d.Limits
		if limits.MaxFileBytes == 0 {
			limits = DefaultLimits()
		}
		definition, err := ParseWithLimits(file.Content, limits)
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("parse workflow %s: %w", path, err))
			continue
		}
		definition.Path, definition.CommitSHA = path, commit
		definitions = append(definitions, definition)
	}
	return definitions, failures
}

// Discover is the functional form used by callers that do not need to retain
// a FileDiscovery value.
func Discover(ctx context.Context, content ContentReader, storageID, revision string) ([]Definition, error) {
	return (FileDiscovery{Content: content}).Discover(ctx, storageID, revision)
}
