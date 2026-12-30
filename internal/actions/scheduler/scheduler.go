// Package scheduler builds and drains the durable job graph for Actions runs.
// It owns the state transitions that protect a job from two workers, enforce
// dependency completion, and recover a worker that stopped heartbeating.
package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/expr"
	"github.com/go-gitnest/GitNest/internal/actions/workflow"
	"github.com/google/uuid"
)

var (
	ErrStoreNotConfigured     = errors.New("actions scheduler store is not configured")
	ErrJobNotFound            = errors.New("actions job not found")
	ErrLeaseLost              = errors.New("actions job lease is no longer held")
	ErrInvalidJob             = errors.New("actions job is invalid")
	ErrUnknownNeed            = workflow.ErrUnknownNeed
	ErrJobCycle               = workflow.ErrJobCycle
	ErrMatrixSecret           = workflow.ErrMatrixSecret
	ErrMatrixInvalid          = workflow.ErrMatrixInvalid
	ErrMatrixJobLimit         = workflow.ErrMatrixJobLimit
	ErrMatrixJobLimitExceeded = workflow.ErrMatrixJobLimitExceeded
)

// State is the durable lifecycle state of a job. The four terminal states are
// deliberately explicit because skipped and cancelled jobs unblock different
// observability and rerun decisions even though neither executes steps.
type State string

const (
	StateQueued     State = "queued"
	StateInProgress State = "in_progress"
	StateRunning    State = StateInProgress
	StateSuccess    State = "success"
	StateFailure    State = "failure"
	StateSkipped    State = "skipped"
	StateCancelled  State = "cancelled"
	StatePending    State = StateQueued
	StateFailed     State = StateFailure
	StateCompleted  State = StateSuccess

	Queued     = StateQueued
	InProgress = StateInProgress
	Success    = StateSuccess
	Failure    = StateFailure
	Skipped    = StateSkipped
	Cancelled  = StateCancelled
)

func (s State) Terminal() bool {
	switch s {
	case StateSuccess, StateFailure, StateSkipped, StateCancelled:
		return true
	default:
		return false
	}
}

func (s State) String() string { return string(s) }

// Job is a materialized workflow job. JobID is the stable key from the
// workflow file, while ID is the durable UUID used by workers and leases.
type Job struct {
	ID             string    `json:"id"`
	RunID          string    `json:"run_id"`
	JobID          string    `json:"job_id"`
	Key            string    `json:"-"`
	Name           string    `json:"name,omitempty"`
	Needs          []string  `json:"needs,omitempty"`
	If             string    `json:"if,omitempty"`
	State          State     `json:"state"`
	RunnerID       string    `json:"runner_id,omitempty"`
	Attempt        int       `json:"attempt"`
	LeaseExpiresAt time.Time `json:"lease_expires_at,omitempty"`
	HeartbeatAt    time.Time `json:"heartbeat_at,omitempty"`
	// LeaseExpiry and Heartbeat are compatibility aliases for callers that use
	// the shorter names. Stores keep both pairs synchronized on reads and writes.
	LeaseExpiry   time.Time       `json:"-"`
	Heartbeat     time.Time       `json:"-"`
	Matrix        json.RawMessage `json:"matrix,omitempty"`
	MatrixPayload json.RawMessage `json:"matrix_payload,omitempty"`
	Error         string          `json:"error,omitempty"`
	CreatedAt     time.Time       `json:"created_at,omitempty"`
	StartedAt     time.Time       `json:"started_at,omitempty"`
	CompletedAt   time.Time       `json:"completed_at,omitempty"`
}

func (j *Job) normalize() {
	if j.ID == "" {
		j.ID = uuid.NewString()
	}
	if j.JobID == "" {
		j.JobID = j.Key
	}
	if j.Key == "" {
		j.Key = j.JobID
	}
	if j.State == "" {
		j.State = StateQueued
	}
	if j.Needs == nil {
		// json.Marshal(nil) is "null", which the workflow_jobs needs
		// check (jsonb_typeof = 'array') rejects.
		j.Needs = []string{}
	}
	if len(j.MatrixPayload) == 0 && len(j.Matrix) > 0 {
		j.MatrixPayload = append(json.RawMessage(nil), j.Matrix...)
	}
	if len(j.Matrix) == 0 && len(j.MatrixPayload) > 0 {
		j.Matrix = append(json.RawMessage(nil), j.MatrixPayload...)
	}
	if j.LeaseExpiresAt.IsZero() {
		j.LeaseExpiresAt = j.LeaseExpiry
	}
	if j.LeaseExpiry.IsZero() {
		j.LeaseExpiry = j.LeaseExpiresAt
	}
	if j.HeartbeatAt.IsZero() {
		j.HeartbeatAt = j.Heartbeat
	}
	if j.Heartbeat.IsZero() {
		j.Heartbeat = j.HeartbeatAt
	}
}

// JobDefinition is a graph node before it is materialized into a run. The
// Workflow field preserves the complete parsed job for the executor that will
// consume a claimed row.
type JobDefinition struct {
	ID       string
	Name     string
	Needs    []string
	If       string
	Workflow workflow.Job
}

type Node = JobDefinition

// Graph is a validated DAG. Order is deterministic topological order, which
// makes expansion and error reporting stable across map iteration order.
type Graph struct {
	Jobs  map[string]JobDefinition
	Nodes map[string]JobDefinition
	order []string
}

func (g Graph) Order() []string { return append([]string(nil), g.order...) }

// BuildGraph validates unknown needs and cycles. Workflow parsing calls the
// same validation, but this entry point also protects definitions read from
// durable JSON after a restart.
func BuildGraph(jobs map[string]workflow.Job) (Graph, error) {
	if err := workflow.ValidateJobGraph(jobs); err != nil {
		return Graph{}, err
	}
	ids := make([]string, 0, len(jobs))
	for id := range jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	result := Graph{Jobs: make(map[string]JobDefinition, len(jobs)), Nodes: make(map[string]JobDefinition, len(jobs))}
	for _, id := range ids {
		job := jobs[id]
		definition := JobDefinition{ID: id, Name: job.Name, Needs: append([]string(nil), job.Needs...), If: job.If, Workflow: job}
		result.Jobs[id], result.Nodes[id] = definition, definition
	}
	marks := make(map[string]uint8, len(jobs))
	var visit func(string) error
	visit = func(id string) error {
		switch marks[id] {
		case 1:
			return fmt.Errorf("%w at job %q", ErrJobCycle, id)
		case 2:
			return nil
		}
		marks[id] = 1
		needs := append([]string(nil), result.Jobs[id].Needs...)
		sort.Strings(needs)
		for _, need := range needs {
			if err := visit(need); err != nil {
				return err
			}
		}
		marks[id] = 2
		result.order = append(result.order, id)
		return nil
	}
	for _, id := range ids {
		if err := visit(id); err != nil {
			return Graph{}, err
		}
	}
	return result, nil
}

func BuildDAG(jobs map[string]workflow.Job) (Graph, error) { return BuildGraph(jobs) }
func BuildDefinitionGraph(definition workflow.Definition) (Graph, error) {
	return BuildGraph(definition.Jobs)
}
func ValidateGraph(jobs map[string]workflow.Job) error {
	_, err := BuildGraph(jobs)
	return err
}

// DefaultMatrixJobLimit is the explicit per-workflow materialization cap. It
// counts ordinary jobs as well as every matrix combination, so a run either
// creates its complete planned job set or creates none of it.
const DefaultMatrixJobLimit = workflow.MaxMatrixJobs

var matrixSecretReference = regexp.MustCompile(`(?i)(^|[^a-z0-9_])secrets\s*(?:\.|\[)`)

// Expand materializes every node in a run as a queued row. Matrix values are
// expanded here, while the run is being created, rather than when a worker
// claims a job. This makes the complete planned job set durable and visible.
func Expand(runID string, definition workflow.Definition) ([]Job, error) {
	return ExpandWithLimit(runID, definition, DefaultMatrixJobLimit)
}

// ExpandWithLimit is Expand with an operator- or test-supplied generated-job
// cap. The error is returned before any rows are handed to a store.
func ExpandWithLimit(runID string, definition workflow.Definition, maxJobs int) ([]Job, error) {
	if strings.TrimSpace(runID) == "" {
		return nil, fmt.Errorf("%w: run ID is required", ErrInvalidJob)
	}
	if len(definition.Jobs) == 0 {
		return nil, fmt.Errorf("%w: workflow has no jobs", ErrInvalidJob)
	}
	if maxJobs <= 0 {
		maxJobs = DefaultMatrixJobLimit
	}
	graph, err := BuildGraph(definition.Jobs)
	if err != nil {
		return nil, err
	}
	type expanded struct {
		key    string
		matrix map[string]any
	}
	variants := make(map[string][]expanded, len(graph.order))
	total := 0
	for _, id := range graph.order {
		values, err := expandMatrix(graph.Jobs[id].Workflow.Strategy.Matrix, maxJobs-total)
		if err != nil {
			if errors.Is(err, ErrMatrixJobLimit) {
				return nil, fmt.Errorf("%w: job %q exceeds the workflow cap of %d jobs", err, id, maxJobs)
			}
			return nil, fmt.Errorf("job %q: %w", id, err)
		}
		items := make([]expanded, len(values))
		for index, value := range values {
			key := id
			if len(graph.Jobs[id].Workflow.Strategy.Matrix) > 0 {
				key = id + "[" + strconv.Itoa(index) + "]"
			}
			items[index] = expanded{key: key, matrix: value}
		}
		variants[id] = items
		total += len(items)
	}

	jobs := make([]Job, 0, total)
	for _, id := range graph.order {
		node := graph.Jobs[id]
		for _, variant := range variants[id] {
			needs := make([]string, 0)
			for _, need := range node.Needs {
				for _, dependency := range variants[need] {
					needs = append(needs, dependency.key)
				}
			}
			matrix, marshalErr := json.Marshal(variant.matrix)
			if marshalErr != nil {
				return nil, fmt.Errorf("%w: matrix for job %q: %v", ErrInvalidJob, id, marshalErr)
			}
			jobs = append(jobs, Job{ID: uuid.NewString(), RunID: runID, JobID: variant.key, Key: variant.key,
				Name: node.Name, Needs: needs, If: node.If, State: StateQueued,
				Matrix: matrix, MatrixPayload: append(json.RawMessage(nil), matrix...)})
		}
	}
	return jobs, nil
}

// ExpandWithCap is a descriptive alias used by run-admission callers.
func ExpandWithCap(runID string, definition workflow.Definition, maxJobs int) ([]Job, error) {
	return ExpandWithLimit(runID, definition, maxJobs)
}

func ExpandWithWorkflowLimits(runID string, definition workflow.Definition, limits workflow.Limits) ([]Job, error) {
	return ExpandWithLimit(runID, definition, limits.MaxMatrixJobs)
}

// ExpandMatrix returns the deterministic combinations for one strategy. It is
// exported so validation and acceptance tests can inspect the same semantics
// used by run creation.
func ExpandMatrix(matrix map[string]any) ([]map[string]any, error) {
	return expandMatrix(matrix, DefaultMatrixJobLimit)
}

func expandMatrix(matrix map[string]any, limit int) ([]map[string]any, error) {
	if len(matrix) == 0 {
		if limit == 0 {
			return nil, ErrMatrixJobLimit
		}
		return []map[string]any{{}}, nil
	}
	if err := workflow.ValidateMatrix(matrix); err != nil {
		return nil, err
	}
	if err := rejectSecretMatrixValue(matrix); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(matrix))
	baseKeys := make(map[string]bool, len(matrix))
	for key := range matrix {
		if key != "include" && key != "exclude" {
			keys = append(keys, key)
			baseKeys[key] = true
		}
	}
	sort.Strings(keys)
	var base []map[string]any
	excludes := matrixObjects(matrix["exclude"])
	current := make(map[string]any, len(keys))
	axes := make([][]any, len(keys))
	for i, key := range keys {
		axes[i], _ = matrixList(matrix[key])
	}
	// Stop before allocating more than the job cap. Also bound work spent
	// traversing a product that is mostly filtered out by exclusions.
	budget := 1 << 20
	var visit func(int) error
	visit = func(axis int) error {
		for _, exclude := range excludes {
			budget--
			if budget < 0 {
				return fmt.Errorf("%w: matrix exclusions are too complex", ErrMatrixInvalid)
			}
			if matrixMatches(current, exclude) {
				return nil
			}
		}
		if axis == len(keys) {
			if len(base) == limit {
				return ErrMatrixJobLimit
			}
			base = append(base, cloneMap(current))
			return nil
		}
		key := keys[axis]
		for _, value := range axes[axis] {
			current[key] = value
			if err := visit(axis + 1); err != nil {
				return err
			}
		}
		delete(current, key)
		return nil
	}
	if len(keys) > 0 {
		if err := visit(0); err != nil {
			return nil, err
		}
	}

	// Standalone includes cannot absorb later include entries.
	originalCount := len(base)

	for _, item := range matrixObjects(matrix["include"]) {
		matched := false
		for _, current := range base[:originalCount] {
			compatible := true
			for key, value := range item {
				if baseKeys[key] {
					if original, exists := current[key]; exists && !matrixEqual(original, value) {
						compatible = false
						break
					}
				}
			}
			if compatible {
				for key, value := range item {
					if !baseKeys[key] {
						current[key] = value
					}
				}
				matched = true
			}
		}
		if !matched {
			if len(base) == limit {
				return nil, ErrMatrixJobLimit
			}
			base = append(base, item)
		}
	}

	return base, nil
}

func matrixMatches(combination, pattern map[string]any) bool {
	for key, value := range pattern {
		if original, exists := combination[key]; !exists || !matrixEqual(original, value) {
			return false
		}
	}
	return true
}

func rejectSecretMatrixValue(value any) error {
	var walk func(any) error
	walk = func(current any) error {
		switch value := current.(type) {
		case string:
			if matrixSecretReference.MatchString(value) {
				return ErrMatrixSecret
			}
		case map[string]any:
			for key, item := range value {
				if err := walk(key); err != nil {
					return err
				}
				if err := walk(item); err != nil {
					return err
				}
			}
		case []any:
			for _, item := range value {
				if err := walk(item); err != nil {
					return err
				}
			}
		default:
			rv := reflect.ValueOf(current)
			if rv.IsValid() && (rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array) {
				for index := 0; index < rv.Len(); index++ {
					if err := walk(rv.Index(index).Interface()); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	return walk(value)
}

func matrixList(value any) ([]any, bool) {
	if value == nil {
		return nil, false
	}
	if list, ok := value.([]any); ok {
		return append([]any(nil), list...), true
	}
	rv := reflect.ValueOf(value)
	if rv.IsValid() && (rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array) {
		list := make([]any, rv.Len())
		for index := range list {
			list[index] = rv.Index(index).Interface()
		}
		return list, true
	}
	return nil, false
}

func matrixObjects(value any) []map[string]any {
	list, ok := matrixList(value)
	if !ok {
		return nil
	}
	result := make([]map[string]any, 0, len(list))
	for _, item := range list {
		switch object := item.(type) {
		case map[string]any:
			result = append(result, cloneMap(object))
		default:
			if converted, ok := stringMap(object); ok {
				result = append(result, converted)
			}
		}
	}
	return result
}

func stringMap(value any) (map[string]any, bool) {
	rv := reflect.ValueOf(value)
	if !rv.IsValid() || rv.Kind() != reflect.Map || rv.Type().Key().Kind() != reflect.String {
		return nil, false
	}
	result := make(map[string]any, rv.Len())
	iter := rv.MapRange()
	for iter.Next() {
		result[iter.Key().String()] = iter.Value().Interface()
	}
	return result, true
}

func cloneMap(value map[string]any) map[string]any {
	result := make(map[string]any, len(value))
	for key, item := range value {
		result[key] = item
	}
	return result
}

func matrixEqual(left, right any) bool {
	if reflect.DeepEqual(left, right) {
		return true
	}
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftJSON) == string(rightJSON)
}

func ExpandRun(runID string, definition workflow.Definition) ([]Job, error) {
	return Expand(runID, definition)
}

func ExpandJobs(runID string, definition workflow.Definition) ([]Job, error) {
	return Expand(runID, definition)
}

type Store interface {
	InsertJobs(context.Context, []Job) error
	ListJobs(context.Context, string) ([]Job, error)
	Claim(context.Context, string, time.Time, time.Duration, int) (*Job, error)
	Heartbeat(context.Context, string, string, int, time.Time, time.Duration) error
	Complete(context.Context, string, string, int, State, string, time.Time) error
	RequeueExpired(context.Context, time.Time, int) error
}

type Materializer interface {
	InsertJobs(context.Context, []Job) error
}

func ExpandAndStore(ctx context.Context, store Materializer, runID string, definition workflow.Definition) ([]Job, error) {
	if store == nil {
		return nil, ErrStoreNotConfigured
	}
	jobs, err := Expand(runID, definition)
	if err != nil {
		return nil, err
	}
	if err := store.InsertJobs(ctx, jobs); err != nil {
		return nil, err
	}
	return jobs, nil
}

type Config struct {
	InstanceConcurrency int
	LeaseDuration       time.Duration
	MaxAttempts         int
}

func DefaultConfig() Config {
	return Config{InstanceConcurrency: 1, LeaseDuration: 60 * time.Second, MaxAttempts: 3}
}

func (c Config) normalize() Config {
	if c.InstanceConcurrency < 0 {
		c.InstanceConcurrency = 0
	}
	if c.LeaseDuration <= 0 {
		c.LeaseDuration = 60 * time.Second
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 3
	}
	return c
}

type Scheduler struct {
	store  Store
	config Config
	now    func() time.Time
}

type Service = Scheduler

func New(store Store, config Config) *Scheduler {
	return &Scheduler{store: store, config: config.normalize(), now: time.Now}
}

func NewScheduler(store Store, config Config) *Scheduler { return New(store, config) }
func NewService(store Store, config Config) *Scheduler   { return New(store, config) }

func NewWithConcurrency(store Store, limit int) *Scheduler {
	return New(store, Config{InstanceConcurrency: limit})
}

func (s *Scheduler) WithClock(now func() time.Time) *Scheduler {
	if now != nil {
		s.now = now
	}
	return s
}

func (s *Scheduler) Claim(ctx context.Context, workerID string) (*Job, error) {
	if s == nil || s.store == nil {
		return nil, ErrStoreNotConfigured
	}
	now := s.now().UTC()
	if err := s.store.RequeueExpired(ctx, now, s.config.MaxAttempts); err != nil {
		return nil, err
	}
	return s.store.Claim(ctx, workerID, now, s.config.LeaseDuration, s.config.InstanceConcurrency)
}

func (s *Scheduler) ClaimRunnable(ctx context.Context, workerID string) (*Job, error) {
	return s.Claim(ctx, workerID)
}

func (s *Scheduler) Heartbeat(ctx context.Context, job Job) error {
	if s == nil || s.store == nil {
		return ErrStoreNotConfigured
	}
	return s.store.Heartbeat(ctx, job.ID, job.RunnerID, job.Attempt, s.now().UTC(), s.config.LeaseDuration)
}

func (s *Scheduler) Complete(ctx context.Context, job Job, state State, message string) error {
	if s == nil || s.store == nil {
		return ErrStoreNotConfigured
	}
	if !state.Terminal() {
		return fmt.Errorf("%w: completion state %q is not terminal", ErrInvalidJob, state)
	}
	return s.store.Complete(ctx, job.ID, job.RunnerID, job.Attempt, state, message, s.now().UTC())
}

func (s *Scheduler) ReconcileExpired(ctx context.Context) error {
	if s == nil || s.store == nil {
		return ErrStoreNotConfigured
	}
	return s.store.RequeueExpired(ctx, s.now().UTC(), s.config.MaxAttempts)
}

// MemoryStore provides the same compare-and-swap lease semantics as the SQL
// store. The mutex is the in-process equivalent of FOR UPDATE SKIP LOCKED and
// lets race tests contend workers without a database dependency.
type MemoryStore struct {
	mu   sync.Mutex
	jobs map[string]Job
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{jobs: make(map[string]Job)} }

func (m *MemoryStore) InsertJobs(_ context.Context, jobs []Job) error {
	if m == nil {
		return ErrStoreNotConfigured
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	byRunKey := make(map[string]struct{}, len(jobs))
	for _, input := range jobs {
		job := input
		job.normalize()
		if job.RunID == "" || job.JobID == "" {
			return fmt.Errorf("%w: run and job IDs are required", ErrInvalidJob)
		}
		key := job.RunID + "\x00" + job.JobID
		if _, ok := byRunKey[key]; ok {
			return fmt.Errorf("%w: duplicate job %q", ErrInvalidJob, job.JobID)
		}
		byRunKey[key] = struct{}{}
		if existing, ok := m.jobs[job.ID]; ok && (existing.RunID != job.RunID || existing.JobID != job.JobID) {
			return fmt.Errorf("%w: duplicate job ID", ErrInvalidJob)
		}
	}
	for _, input := range jobs {
		job := input
		job.normalize()
		for _, need := range job.Needs {
			found := false
			for _, candidate := range jobs {
				if candidate.RunID == job.RunID && candidate.JobID == need {
					found = true
					break
				}
			}
			if !found {
				for _, candidate := range m.jobs {
					if candidate.RunID == job.RunID && candidate.JobID == need {
						found = true
						break
					}
				}
			}
			if !found {
				return fmt.Errorf("%w: job %q needs %q", ErrUnknownNeed, job.JobID, need)
			}
		}
	}
	for _, input := range jobs {
		job := input
		job.normalize()
		if _, exists := m.jobs[job.ID]; !exists {
			m.jobs[job.ID] = job
		}
	}
	return nil
}

func (m *MemoryStore) ListJobs(_ context.Context, runID string) ([]Job, error) {
	if m == nil {
		return nil, ErrStoreNotConfigured
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]Job, 0)
	for _, job := range m.jobs {
		if job.RunID == runID {
			job.normalize()
			result = append(result, job)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].JobID < result[j].JobID })
	return result, nil
}

func (m *MemoryStore) GetJob(_ context.Context, id string) (Job, error) {
	if m == nil {
		return Job{}, ErrStoreNotConfigured
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.jobs[id]
	if !ok {
		return Job{}, ErrJobNotFound
	}
	job.normalize()
	return job, nil
}

func (m *MemoryStore) Claim(ctx context.Context, workerID string, now time.Time, lease time.Duration, maxRunning int) (*Job, error) {
	if m == nil {
		return nil, ErrStoreNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(workerID) == "" {
		return nil, fmt.Errorf("%w: runner ID is required", ErrInvalidJob)
	}
	if lease <= 0 {
		return nil, fmt.Errorf("%w: lease duration must be positive", ErrInvalidJob)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now = now.UTC()
	m.expireLocked(now, 3)
	if maxRunning > 0 && m.runningLocked() >= maxRunning {
		return nil, nil
	}
	for {
		candidates := m.sortedQueuedLocked()
		changed := false
		var selected *Job
		for _, candidate := range candidates {
			job := m.jobs[candidate.ID]
			deps, ready := m.dependenciesLocked(job)
			if !ready {
				continue
			}
			run, conditionErr := condition(job, deps)
			if conditionErr != nil {
				job.State, job.Error, job.CompletedAt = StateFailure, conditionErr.Error(), now
				m.jobs[job.ID] = job
				changed = true
				continue
			}
			if !run {
				job.State, job.CompletedAt = StateSkipped, now
				m.jobs[job.ID] = job
				changed = true
				continue
			}
			if selected == nil {
				copy := job
				selected = &copy
			}
		}
		if selected != nil {
			if maxRunning > 0 && m.runningLocked() >= maxRunning {
				return nil, nil
			}
			selected.State = StateInProgress
			selected.RunnerID = workerID
			selected.Attempt++
			selected.StartedAt = now
			selected.HeartbeatAt = now
			selected.Heartbeat = now
			selected.LeaseExpiresAt = now.Add(lease)
			selected.LeaseExpiry = selected.LeaseExpiresAt
			m.jobs[selected.ID] = *selected
			return selected, nil
		}
		if !changed {
			return nil, nil
		}
		// Re-scan after propagating a skip or malformed condition through a
		// chain. This never loops forever because every change is terminal.
	}
}

func (m *MemoryStore) ClaimJob(ctx context.Context, workerID string, now time.Time, lease time.Duration, maxRunning ...int) (*Job, error) {
	limit := 0
	if len(maxRunning) > 0 {
		limit = maxRunning[0]
	}
	return m.Claim(ctx, workerID, now, lease, limit)
}

func (m *MemoryStore) ClaimRunnable(ctx context.Context, workerID string, now time.Time, lease time.Duration, maxRunning ...int) (*Job, error) {
	return m.ClaimJob(ctx, workerID, now, lease, maxRunning...)
}

func (m *MemoryStore) Heartbeat(_ context.Context, id, runnerID string, attempt int, now time.Time, lease time.Duration) error {
	if m == nil {
		return ErrStoreNotConfigured
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.jobs[id]
	if !ok {
		return ErrJobNotFound
	}
	if job.State != StateInProgress || job.RunnerID != runnerID || job.Attempt != attempt || !job.LeaseExpiresAt.After(now) {
		return ErrLeaseLost
	}
	job.HeartbeatAt, job.Heartbeat = now.UTC(), now.UTC()
	job.LeaseExpiresAt, job.LeaseExpiry = now.UTC().Add(lease), now.UTC().Add(lease)
	m.jobs[id] = job
	return nil
}

func (m *MemoryStore) Complete(_ context.Context, id, runnerID string, attempt int, state State, message string, now time.Time) error {
	if m == nil {
		return ErrStoreNotConfigured
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.jobs[id]
	if !ok {
		return ErrJobNotFound
	}
	if job.State != StateInProgress || job.RunnerID != runnerID || job.Attempt != attempt || !job.LeaseExpiresAt.After(now) {
		return ErrLeaseLost
	}
	job.State, job.Error, job.CompletedAt = state, message, now.UTC()
	job.LeaseExpiresAt, job.LeaseExpiry = time.Time{}, time.Time{}
	job.HeartbeatAt, job.Heartbeat = time.Time{}, time.Time{}
	m.jobs[id] = job
	return nil
}

func (m *MemoryStore) RequeueExpired(_ context.Context, now time.Time, maxAttempts int) error {
	if m == nil {
		return ErrStoreNotConfigured
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireLocked(now.UTC(), maxAttempts)
	return nil
}

func (m *MemoryStore) expireLocked(now time.Time, maxAttempts int) {
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	for id, job := range m.jobs {
		if job.State != StateInProgress || job.LeaseExpiresAt.IsZero() || job.LeaseExpiresAt.After(now) {
			continue
		}
		job.RunnerID = ""
		job.LeaseExpiresAt, job.LeaseExpiry = time.Time{}, time.Time{}
		job.HeartbeatAt, job.Heartbeat = time.Time{}, time.Time{}
		if job.Attempt < maxAttempts {
			job.State = StateQueued
		} else {
			job.State, job.Error, job.CompletedAt = StateFailure, "job lease expired", now
		}
		m.jobs[id] = job
	}
}

func (m *MemoryStore) runningLocked() int {
	count := 0
	for _, job := range m.jobs {
		if job.State == StateInProgress {
			count++
		}
	}
	return count
}

func (m *MemoryStore) sortedQueuedLocked() []Job {
	result := make([]Job, 0)
	for _, job := range m.jobs {
		if job.State == StateQueued {
			result = append(result, job)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].CreatedAt.Equal(result[j].CreatedAt) {
			if result[i].RunID == result[j].RunID {
				return result[i].JobID < result[j].JobID
			}
			return result[i].RunID < result[j].RunID
		}
		return result[i].CreatedAt.Before(result[j].CreatedAt)
	})
	return result
}

func (m *MemoryStore) dependenciesLocked(job Job) ([]Job, bool) {
	deps := make([]Job, 0, len(job.Needs))
	byKey := make(map[string]Job)
	for _, candidate := range m.jobs {
		if candidate.RunID == job.RunID {
			byKey[candidate.JobID] = candidate
		}
	}
	for _, need := range job.Needs {
		dependency, ok := byKey[need]
		if !ok || !dependency.State.Terminal() {
			return nil, false
		}
		deps = append(deps, dependency)
	}
	return deps, true
}

func condition(job Job, deps []Job) (bool, error) {
	conditionText := strings.TrimSpace(job.If)
	if conditionText == "" {
		for _, dependency := range deps {
			if dependency.State != StateSuccess {
				return false, nil
			}
		}
		return true, nil
	}
	needs := make(map[string]any, len(deps))
	failed, cancelled := false, false
	for _, dependency := range deps {
		needs[dependency.JobID] = map[string]any{"result": string(dependency.State), "conclusion": string(dependency.State)}
		failed = failed || dependency.State == StateFailure
		cancelled = cancelled || dependency.State == StateCancelled
	}
	value, err := expr.Evaluate(conditionText, expr.Context{Needs: needs, Failed: failed, Cancelled: cancelled})
	if err != nil {
		return false, fmt.Errorf("if expression parse error: %w", err)
	}
	return expressionTruthy(value), nil
}

func expressionTruthy(value any) bool {
	if value == nil {
		return false
	}
	switch value := value.(type) {
	case bool:
		return value
	case string:
		return value != ""
	case float64:
		return value != 0
	default:
		return true
	}
}

// PostgresStore is the durable queue implementation. Claim takes an advisory
// transaction lock while counting in-progress rows so concurrent schedulers
// share one instance cap, then locks a candidate row with SKIP LOCKED.
type PostgresStore struct{ db *sql.DB }

func NewPostgresStore(db *sql.DB) *PostgresStore { return &PostgresStore{db: db} }

func (s *PostgresStore) InsertJobs(ctx context.Context, jobs []Job) error {
	if s == nil || s.db == nil {
		return ErrStoreNotConfigured
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.insertJobsTx(ctx, tx, jobs); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) InsertJobsTx(ctx context.Context, tx *sql.Tx, jobs []Job) error {
	if s == nil || tx == nil {
		return ErrStoreNotConfigured
	}
	return s.insertJobsTx(ctx, tx, jobs)
}

func (s *PostgresStore) insertJobsTx(ctx context.Context, tx *sql.Tx, jobs []Job) error {
	if len(jobs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(jobs))
	jobKeys := make(map[string]struct{}, len(jobs))
	for _, input := range jobs {
		job := input
		job.normalize()
		key := job.RunID + "\x00" + job.JobID
		if job.RunID == "" || job.JobID == "" {
			return fmt.Errorf("%w: run and job IDs are required", ErrInvalidJob)
		}
		if _, ok := seen[key]; ok {
			return fmt.Errorf("%w: duplicate job %q", ErrInvalidJob, job.JobID)
		}
		seen[key] = struct{}{}
		jobKeys[job.RunID+"\x00"+job.JobID] = struct{}{}
	}
	for _, input := range jobs {
		for _, need := range input.Needs {
			if _, ok := jobKeys[input.RunID+"\x00"+need]; ok {
				continue
			}
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_jobs WHERE run_id = $1 AND job_key = $2)`, input.RunID, need).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("%w: job %q needs %q", ErrUnknownNeed, input.JobID, need)
			}
		}
	}
	for _, input := range jobs {
		job := input
		job.normalize()
		needs, err := json.Marshal(job.Needs)
		if err != nil {
			return err
		}
		matrix := job.MatrixPayload
		if len(matrix) == 0 {
			matrix = job.Matrix
		}
		if len(matrix) == 0 {
			matrix = []byte(`{}`)
		}
		created := job.CreatedAt
		if created.IsZero() {
			created = time.Now().UTC()
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO workflow_jobs
				(id, run_id, job_key, name, needs, if_expression, state, runner_id, attempt,
				 lease_expires_at, heartbeat_at, matrix_payload, error, created_at, started_at, completed_at)
			VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, NULLIF($10, '')::timestamptz,
				NULLIF($11, '')::timestamptz, $12::jsonb, $13, $14, NULLIF($15, '')::timestamptz, NULLIF($16, '')::timestamptz)
			ON CONFLICT (run_id, job_key) DO NOTHING`, job.ID, job.RunID, job.JobID, job.Name,
			string(needs), job.If, string(job.State), job.RunnerID, job.Attempt, formatTime(job.LeaseExpiresAt),
			formatTime(job.HeartbeatAt), string(matrix), job.Error, created, formatTime(job.StartedAt), formatTime(job.CompletedAt))
		if err != nil {
			return fmt.Errorf("insert workflow job %q: %w", job.JobID, err)
		}
	}
	return nil
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func (s *PostgresStore) ListJobs(ctx context.Context, runID string) ([]Job, error) {
	if s == nil || s.db == nil {
		return nil, ErrStoreNotConfigured
	}
	rows, err := s.db.QueryContext(ctx, jobSelect+` j WHERE j.run_id = $1 ORDER BY j.created_at, j.id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]Job, 0)
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, job)
	}
	return result, rows.Err()
}

func (s *PostgresStore) GetJob(ctx context.Context, id string) (Job, error) {
	if s == nil || s.db == nil {
		return Job{}, ErrStoreNotConfigured
	}
	job, err := scanJob(s.db.QueryRowContext(ctx, jobSelect+` j WHERE j.id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrJobNotFound
	}
	return job, err
}

func (s *PostgresStore) Claim(ctx context.Context, workerID string, now time.Time, lease time.Duration, maxRunning int) (*Job, error) {
	if s == nil || s.db == nil {
		return nil, ErrStoreNotConfigured
	}
	if strings.TrimSpace(workerID) == "" || lease <= 0 {
		return nil, fmt.Errorf("%w: runner ID and positive lease are required", ErrInvalidJob)
	}
	if err := s.RequeueExpired(ctx, now.UTC(), 3); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('gitnest:workflow_jobs:claim'))`); err != nil {
		return nil, err
	}
	if maxRunning > 0 {
		var running int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM workflow_jobs WHERE state = 'in_progress'`).Scan(&running); err != nil {
			return nil, err
		}
		if running >= maxRunning {
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return nil, nil
		}
	}
	now = now.UTC()
	for {
		row := tx.QueryRowContext(ctx, jobSelect+` j WHERE j.state = 'queued'
			AND NOT EXISTS (
				SELECT 1
				FROM jsonb_array_elements_text(j.needs) AS required(job_key)
				LEFT JOIN workflow_jobs AS dependency
				  ON dependency.run_id = j.run_id AND dependency.job_key = required.job_key
				WHERE dependency.id IS NULL
				   OR dependency.state NOT IN ('success', 'failure', 'skipped', 'cancelled')
			)
			ORDER BY j.created_at, j.id LIMIT 1 FOR UPDATE OF j SKIP LOCKED`)
		job, scanErr := scanJob(row)
		if errors.Is(scanErr, sql.ErrNoRows) {
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return nil, nil
		}
		if scanErr != nil {
			return nil, scanErr
		}
		deps, err := postgresDependencies(ctx, tx, job.RunID, job.Needs)
		if err != nil {
			return nil, err
		}
		run, conditionErr := condition(job, deps)
		if conditionErr != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE workflow_jobs SET state = 'failure', error = $2, completed_at = $3 WHERE id = $1 AND state = 'queued'`, job.ID, conditionErr.Error(), now); err != nil {
				return nil, err
			}
			continue
		}
		if !run {
			if _, err := tx.ExecContext(ctx, `UPDATE workflow_jobs SET state = 'skipped', completed_at = $2 WHERE id = $1 AND state = 'queued'`, job.ID, now); err != nil {
				return nil, err
			}
			continue
		}
		job.Attempt++
		job.State, job.RunnerID = StateInProgress, workerID
		job.StartedAt, job.HeartbeatAt = now, now
		job.Heartbeat = now
		job.LeaseExpiresAt = now.Add(lease)
		job.LeaseExpiry = job.LeaseExpiresAt
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_jobs SET state = 'in_progress', runner_id = $2, attempt = $3, lease_expires_at = $4, heartbeat_at = $5, started_at = COALESCE(started_at, $5) WHERE id = $1 AND state = 'queued'`, job.ID, workerID, job.Attempt, job.LeaseExpiresAt, now); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &job, nil
	}
}

func (s *PostgresStore) ClaimJob(ctx context.Context, workerID string, now time.Time, lease time.Duration, maxRunning ...int) (*Job, error) {
	limit := 0
	if len(maxRunning) > 0 {
		limit = maxRunning[0]
	}
	return s.Claim(ctx, workerID, now, lease, limit)
}

func (s *PostgresStore) ClaimRunnable(ctx context.Context, workerID string, now time.Time, lease time.Duration, maxRunning ...int) (*Job, error) {
	return s.ClaimJob(ctx, workerID, now, lease, maxRunning...)
}

func (s *PostgresStore) Heartbeat(ctx context.Context, id, runnerID string, attempt int, now time.Time, lease time.Duration) error {
	if s == nil || s.db == nil {
		return ErrStoreNotConfigured
	}
	result, err := s.db.ExecContext(ctx, `UPDATE workflow_jobs SET heartbeat_at = $4, lease_expires_at = $5 WHERE id = $1 AND state = 'in_progress' AND runner_id = $2 AND attempt = $3 AND lease_expires_at > $4`, id, runnerID, attempt, now.UTC(), now.UTC().Add(lease))
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrLeaseLost
	}
	return nil
}

func (s *PostgresStore) Complete(ctx context.Context, id, runnerID string, attempt int, state State, message string, now time.Time) error {
	return s.complete(ctx, id, runnerID, attempt, state, message, "", now)
}

// CompleteExecution records the runner's conclusion alongside the scheduler's
// dependency state, under the same lease check.
func (s *PostgresStore) CompleteExecution(ctx context.Context, job Job, state State, message, conclusion string, now time.Time) error {
	return s.complete(ctx, job.ID, job.RunnerID, job.Attempt, state, message, conclusion, now)
}

func (s *PostgresStore) complete(ctx context.Context, id, runnerID string, attempt int, state State, message, conclusion string, now time.Time) error {
	if s == nil || s.db == nil {
		return ErrStoreNotConfigured
	}
	if !state.Terminal() {
		return fmt.Errorf("%w: completion state %q is not terminal", ErrInvalidJob, state)
	}
	result, err := s.db.ExecContext(ctx, `UPDATE workflow_jobs SET state = $4, error = $5, completed_at = $6, execution_conclusion = $7, lease_expires_at = NULL, heartbeat_at = NULL, runner_id = '' WHERE id = $1 AND state = 'in_progress' AND runner_id = $2 AND attempt = $3 AND lease_expires_at > $6`, id, runnerID, attempt, string(state), message, now.UTC(), conclusion)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrLeaseLost
	}
	return nil
}

func (s *PostgresStore) RequeueExpired(ctx context.Context, now time.Time, maxAttempts int) error {
	if s == nil || s.db == nil {
		return ErrStoreNotConfigured
	}
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	_, err := s.db.ExecContext(ctx, `UPDATE workflow_jobs SET state = CASE WHEN attempt < $2 THEN 'queued' ELSE 'failure' END,
		runner_id = '', lease_expires_at = NULL, heartbeat_at = NULL,
		error = CASE WHEN attempt < $2 THEN '' ELSE 'job lease expired' END,
		completed_at = CASE WHEN attempt < $2 THEN NULL ELSE $1 END
		WHERE state = 'in_progress' AND lease_expires_at <= $1`, now.UTC(), maxAttempts)
	return err
}

func (s *PostgresStore) ReconcileExpired(ctx context.Context, now time.Time, maxAttempts ...int) error {
	limit := 3
	if len(maxAttempts) > 0 {
		limit = maxAttempts[0]
	}
	return s.RequeueExpired(ctx, now, limit)
}

const jobSelect = `SELECT j.id::text, j.run_id::text, j.job_key, j.name, j.needs, j.if_expression,
	j.state, j.runner_id, j.attempt, j.lease_expires_at, j.heartbeat_at, j.matrix_payload,
	j.error, j.created_at, j.started_at, j.completed_at FROM workflow_jobs AS`

type scanner interface{ Scan(...any) error }

func scanJob(row scanner) (Job, error) {
	var job Job
	var needs, matrix []byte
	var state string
	var runner sql.NullString
	var ifExpression sql.NullString
	var name sql.NullString
	var message sql.NullString
	var lease, heartbeat, started, completed sql.NullTime
	if err := row.Scan(&job.ID, &job.RunID, &job.JobID, &name, &needs, &ifExpression, &state, &runner, &job.Attempt,
		&lease, &heartbeat, &matrix, &message, &job.CreatedAt, &started, &completed); err != nil {
		return Job{}, err
	}
	job.Name, job.If, job.State, job.RunnerID, job.Error = name.String, ifExpression.String, State(state), runner.String, message.String
	job.Key = job.JobID
	if len(needs) > 0 {
		if err := json.Unmarshal(needs, &job.Needs); err != nil {
			return Job{}, err
		}
	}
	job.MatrixPayload = append(json.RawMessage(nil), matrix...)
	job.Matrix = append(json.RawMessage(nil), matrix...)
	if lease.Valid {
		job.LeaseExpiresAt, job.LeaseExpiry = lease.Time, lease.Time
	}
	if heartbeat.Valid {
		job.HeartbeatAt, job.Heartbeat = heartbeat.Time, heartbeat.Time
	}
	if started.Valid {
		job.StartedAt = started.Time
	}
	if completed.Valid {
		job.CompletedAt = completed.Time
	}
	return job, nil
}

func postgresDependencies(ctx context.Context, tx *sql.Tx, runID string, needs []string) ([]Job, error) {
	if len(needs) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id::text, run_id::text, job_key, name, needs, if_expression, state, runner_id, attempt, lease_expires_at, heartbeat_at, matrix_payload, error, created_at, started_at, completed_at FROM workflow_jobs WHERE run_id = $1`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byKey := make(map[string]Job)
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		byKey[job.JobID] = job
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result := make([]Job, 0, len(needs))
	for _, need := range needs {
		job, ok := byKey[need]
		if !ok {
			return nil, fmt.Errorf("%w: job needs %q", ErrUnknownNeed, need)
		}
		result = append(result, job)
	}
	return result, nil
}
