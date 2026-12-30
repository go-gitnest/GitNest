// Package actions owns workflow discovery persistence and event-to-run
// admission.  Job execution is deliberately absent from this package.  The
// run request is the durable boundary a later scheduler consumes.
package actions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/scheduler"
	"github.com/go-gitnest/GitNest/internal/actions/workflow"
	"github.com/google/uuid"
)

type Event = workflow.Event

const (
	EventPush               = workflow.EventPush
	EventPullRequest        = workflow.EventPullRequest
	EventWorkflowDispatch   = workflow.EventWorkflowDispatch
	EventRepositoryDispatch = workflow.EventRepositoryDispatch
	EventSchedule           = workflow.EventSchedule
	EventRelease            = workflow.EventRelease
	EventTag                = workflow.EventTag
)

var (
	ErrNoMatchingWorkflow = errors.New("no workflow matches the event")
	ErrWorkflowNotFound   = errors.New("workflow not found")
	ErrInvalidEvent       = errors.New("invalid actions event")
	ErrMatrixJobLimit     = scheduler.ErrMatrixJobLimit
	ErrMatrixSecret       = scheduler.ErrMatrixSecret
	ErrSecretInMatrix     = scheduler.ErrMatrixSecret
)

const WorkflowDispatchBodyLimit = workflow.MaxRepositoryDispatchBytes

// Workflow is a stored immutable definition revision. A new commit creates a
// new row, so a run never observes a later edit to the same path.
type Workflow struct {
	ID           string
	RepositoryID string
	Path         string
	CommitSHA    string
	Definition   workflow.Definition
	Enabled      bool
	ForkOnly     bool
	CreatedAt    time.Time
}

type RunRequest struct {
	ID             string
	WorkflowID     string
	RepositoryID   string
	EventName      string
	IdempotencyKey string
	ActorID        string
	Ref            string
	HeadSHA        string
	DefinitionSHA  string
	WorkflowPath   string
	Payload        []byte
	ForkNoSecrets  bool
	Status         string
	RunID          string
	PlanningError  string
	// MatrixJobLimit is carried only during admission. It is intentionally not
	// persisted because the workflow/run rows already retain the immutable
	// definition and a later retry uses the current instance policy.
	MatrixJobLimit int `json:"-"`
	CreatedAt      time.Time
}

type Run struct {
	ID            string
	RunRequestID  string
	WorkflowID    string
	RepositoryID  string
	EventName     string
	HeadSHA       string
	DefinitionSHA string
	WorkflowPath  string
	ForkNoSecrets bool
	Status        string
	CreatedAt     time.Time
}

// Store is the durable boundary. EnqueueRunRequest must insert the request
// before creating its run and must make the request key unique per workflow.
type Store interface {
	SaveWorkflow(context.Context, Workflow) (Workflow, error)
	ListWorkflows(context.Context, string) ([]Workflow, error)
	FindWorkflow(context.Context, string, string, string) (Workflow, error)
	FindWorkflowByID(context.Context, string, string) (Workflow, error)
	EnqueueRunRequest(context.Context, RunRequest) (RunRequest, bool, error)
}

type Service struct {
	store          Store
	now            func() time.Time
	limits         workflow.Limits
	workflowTokens *WorkflowTokenService
}

func NewService(store Store) *Service {
	return &Service{store: store, now: time.Now, limits: workflow.DefaultLimits()}
}

func NewDatabaseService(db *sql.DB) *Service { return NewService(NewPostgresStore(db)) }

func (s *Service) WithLimits(limits workflow.Limits) *Service { s.limits = limits; return s }

func (s *Service) WithWorkflowTokens(tokens *WorkflowTokenService) *Service {
	s.workflowTokens = tokens
	return s
}

func (s *Service) MintWorkflowToken(ctx context.Context, runID, repositoryID string, definition workflow.Definition, forkNoSecrets bool, runEnd time.Time) (WorkflowToken, error) {
	if s == nil || s.workflowTokens == nil {
		return WorkflowToken{}, errors.New("workflow token service is not configured")
	}
	return s.workflowTokens.MintForRun(ctx, runID, repositoryID, definition, forkNoSecrets, runEnd)
}

func (s *Service) SaveWorkflow(ctx context.Context, repositoryID string, definition workflow.Definition) (Workflow, error) {
	return s.saveWorkflow(ctx, repositoryID, definition, false)
}

func (s *Service) saveWorkflow(ctx context.Context, repositoryID string, definition workflow.Definition, forkOnly bool) (Workflow, error) {
	if s == nil || s.store == nil {
		return Workflow{}, errors.New("actions store is not configured")
	}
	if repositoryID == "" || definition.Path == "" || definition.CommitSHA == "" {
		return Workflow{}, fmt.Errorf("%w: repository, path, and commit SHA are required", ErrInvalidEvent)
	}
	return s.store.SaveWorkflow(ctx, Workflow{ID: uuid.NewString(), RepositoryID: repositoryID, Path: definition.Path, CommitSHA: definition.CommitSHA, Definition: definition, Enabled: !definition.Disabled, ForkOnly: forkOnly, CreatedAt: s.now()})
}

// DiscoverAndStore reads workflow files at the requested ref and stores each
// exact commit revision. The reader is supplied by the repository content
// service, which has already been resolved through repository permissions.
func (s *Service) DiscoverAndStore(ctx context.Context, repositoryID, storageID, revision string, discovery workflow.FileDiscovery) ([]Workflow, error) {
	definitions, err := discovery.Discover(ctx, storageID, revision)
	if err != nil {
		return nil, err
	}
	result := make([]Workflow, 0, len(definitions))
	for _, definition := range definitions {
		stored, err := s.SaveWorkflow(ctx, repositoryID, definition)
		if err != nil {
			return nil, err
		}
		result = append(result, stored)
	}
	return result, nil
}

// Ingest evaluates all definitions and creates one durable request and one run
// per matching workflow. The idempotency key is stable across duplicate event
// deliveries, and the store's unique constraint makes the operation safe to
// retry after a process restart.
func (s *Service) Ingest(ctx context.Context, repositoryID string, definitions []workflow.Definition, event Event) ([]RunRequest, error) {
	return s.ingest(ctx, repositoryID, definitions, event, false)
}

func (s *Service) ingest(ctx context.Context, repositoryID string, definitions []workflow.Definition, event Event, keepGoingAfterPlanningFailure bool) ([]RunRequest, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("actions store is not configured")
	}
	if repositoryID == "" || event.Name == "" {
		return nil, fmt.Errorf("%w: repository and event name are required", ErrInvalidEvent)
	}
	if event.RepositoryID == "" {
		event.RepositoryID = repositoryID
	} else if event.RepositoryID != repositoryID {
		return nil, fmt.Errorf("%w: event repository does not match target repository", ErrInvalidEvent)
	}
	if event.Name == EventRepositoryDispatch {
		if event.EventType == "" || len(event.EventType) > 100 {
			return nil, fmt.Errorf("%w: repository dispatch event type is required and bounded", ErrInvalidEvent)
		}
		if err := ValidateRepositoryDispatchPayload(event.Payload, s.limits.MaxPayloadBytes); err != nil {
			return nil, err
		}
	}
	if event.Name == EventWorkflowDispatch && event.Inputs == nil {
		event.Inputs = map[string]any{}
	}
	key := EventIdempotencyKey(event)
	fork := event.IsFork || isFork(event, repositoryID)
	requests := make([]RunRequest, 0, len(definitions))
	for _, definition := range definitions {
		if definition.Disabled || !definition.On.Matches(event) {
			continue
		}
		if event.Name == EventWorkflowDispatch {
			if _, err := definition.ValidateDispatchInputs(event.Inputs); err != nil {
				return nil, err
			}
		}
		stored, err := s.saveWorkflow(ctx, repositoryID, definition, fork)
		if err != nil {
			return nil, err
		}
		payload := append([]byte(nil), event.Payload...)
		if event.Name == EventWorkflowDispatch {
			payload, err = json.Marshal(map[string]any{"inputs": event.Inputs})
			if err != nil {
				return nil, fmt.Errorf("%w: workflow dispatch inputs could not be encoded", ErrInvalidEvent)
			}
		}
		if len(payload) == 0 {
			payload = []byte("{}")
		}
		request := RunRequest{ID: uuid.NewString(), WorkflowID: stored.ID, RepositoryID: repositoryID, EventName: event.Name, IdempotencyKey: key, ActorID: event.ActorID, Ref: event.Ref, HeadSHA: event.After, DefinitionSHA: stored.CommitSHA, WorkflowPath: stored.Path, Payload: payload, ForkNoSecrets: fork, Status: "queued", CreatedAt: s.now()}
		request.MatrixJobLimit = s.limits.MaxMatrixJobs
		request, _, err = s.store.EnqueueRunRequest(ctx, request)
		if request.ID != "" {
			requests = append(requests, request)
		}
		if err != nil && (!keepGoingAfterPlanningFailure || request.PlanningError == "") {
			return requests, err
		}
	}
	return requests, nil
}

// IngestEvent is the descriptive alias used by event adapters.
func (s *Service) IngestEvent(ctx context.Context, repositoryID string, definitions []workflow.Definition, event Event) ([]RunRequest, error) {
	return s.Ingest(ctx, repositoryID, definitions, event)
}

// IngestStored evaluates the latest discovered revisions for a repository.
// The repository content lookup and definition storage happen before this
// method, so an event is evaluated against the triggering ref's immutable rows.
func (s *Service) IngestStored(ctx context.Context, repositoryID string, event Event) ([]RunRequest, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("actions store is not configured")
	}
	rows, err := s.store.ListWorkflows(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	definitions := make([]workflow.Definition, 0, len(rows))
	for _, row := range rows {
		if row.Enabled {
			row.Definition.Path, row.Definition.CommitSHA = row.Path, row.CommitSHA
			definitions = append(definitions, row.Definition)
		}
	}
	return s.Ingest(ctx, repositoryID, definitions, event)
}

// IngestPush and IngestPullRequest are the small application-service seams
// used by ref and pull-request event producers. They intentionally take an
// event ID from the producer so replaying a journal entry is idempotent.
func (s *Service) IngestPush(ctx context.Context, repositoryID string, event Event) ([]RunRequest, error) {
	event.Name = EventPush
	event.RepositoryID = repositoryID
	return s.IngestStored(ctx, repositoryID, event)
}

func (s *Service) IngestPullRequest(ctx context.Context, repositoryID string, event Event) ([]RunRequest, error) {
	event.Name = EventPullRequest
	event.RepositoryID = repositoryID
	return s.IngestStored(ctx, repositoryID, event)
}

func (s *Service) FindWorkflowByID(ctx context.Context, repositoryID, id string) (Workflow, error) {
	if s == nil || s.store == nil {
		return Workflow{}, errors.New("actions store is not configured")
	}
	return s.store.FindWorkflowByID(ctx, repositoryID, id)
}

func isFork(event Event, repositoryID string) bool {
	return event.HeadRepositoryID != "" && event.BaseRepositoryID != "" && event.HeadRepositoryID != repositoryID && event.BaseRepositoryID == repositoryID
}

// Dispatch validates typed inputs before admission. The definition must have
// been discovered at the requested ref by the caller, so dispatch cannot use a
// moving default-branch definition accidentally.
func (s *Service) Dispatch(ctx context.Context, repositoryID string, definition workflow.Definition, ref, actorID string, inputs map[string]any) ([]RunRequest, error) {
	validated, err := definition.ValidateDispatchInputs(inputs)
	if err != nil {
		return nil, err
	}
	eventID := uuid.NewString()
	requests, err := s.Ingest(ctx, repositoryID, []workflow.Definition{definition}, Event{Name: EventWorkflowDispatch, ID: eventID, ActorID: actorID, Ref: ref, After: definition.CommitSHA, Inputs: validated})
	if err != nil {
		return nil, err
	}
	if len(requests) == 0 {
		return nil, ErrNoMatchingWorkflow
	}
	return requests, nil
}

func EventIdempotencyKey(event Event) string {
	if event.ID != "" {
		if len(event.ID) <= 512 {
			return event.ID
		}
		// Push occurrence keys include refs, whose bound exceeds the
		// request key column. Keep replay stable for those refs too.
		sum := sha256.Sum256([]byte(event.ID))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	data, _ := json.Marshal(struct {
		Name, RepositoryID, Ref, Before, After, Action, EventType string
		Paths                                                     []string
		Payload                                                   []byte
	}{event.Name, event.RepositoryID, event.Ref, event.Before, event.After, event.Action, event.EventType, event.ChangedPaths, event.Payload})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func ValidateRepositoryDispatchPayload(payload []byte, maxBytes int) error {
	if maxBytes <= 0 {
		maxBytes = workflow.MaxRepositoryDispatchBytes
	}
	if len(payload) > maxBytes {
		return workflow.ErrPayloadTooLarge
	}
	if len(payload) == 0 {
		return nil
	}
	var object map[string]any
	if err := json.Unmarshal(payload, &object); err != nil || object == nil {
		return workflow.ErrInvalidPayload
	}
	return nil
}

// MemoryStore is useful for application-level tests and keeps the event
// admission contract independent from PostgreSQL. It has the same unique key
// and immutable workflow semantics as PostgresStore.
type MemoryStore struct {
	mu        sync.Mutex
	workflows map[string]Workflow
	byKey     map[string]string
	requests  map[string]RunRequest
	runs      map[string]Run
	jobs      map[string][]scheduler.Job
	failures  map[string]EventFailure
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{workflows: map[string]Workflow{}, byKey: map[string]string{}, requests: map[string]RunRequest{}, runs: map[string]Run{}, jobs: map[string][]scheduler.Job{}, failures: map[string]EventFailure{}}
}

func workflowKey(repositoryID, path, sha string) string {
	return repositoryID + "\x00" + path + "\x00" + sha
}

func (m *MemoryStore) SaveWorkflow(_ context.Context, workflowRow Workflow) (Workflow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := workflowKey(workflowRow.RepositoryID, workflowRow.Path, workflowRow.CommitSHA)
	if existing, ok := m.workflows[key]; ok {
		if existing.ForkOnly && !workflowRow.ForkOnly {
			existing.ForkOnly = false
			m.workflows[key] = existing
		}
		return existing, nil
	}
	if workflowRow.ID == "" {
		workflowRow.ID = uuid.NewString()
	}
	m.workflows[key] = workflowRow
	return workflowRow, nil
}

func (m *MemoryStore) ListWorkflows(_ context.Context, repositoryID string) ([]Workflow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	latest := map[string]Workflow{}
	for _, row := range m.workflows {
		if row.RepositoryID != repositoryID || row.ID == "" || row.ForkOnly {
			continue
		}
		current, ok := latest[row.Path]
		if !ok || row.CreatedAt.After(current.CreatedAt) || (row.CreatedAt.Equal(current.CreatedAt) && row.CommitSHA > current.CommitSHA) {
			latest[row.Path] = row
		}
	}
	result := make([]Workflow, 0, len(latest))
	for _, row := range latest {
		result = append(result, row)
	}
	return result, nil
}

func (m *MemoryStore) FindWorkflow(_ context.Context, repositoryID, path, sha string) (Workflow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.workflows[workflowKey(repositoryID, path, sha)]
	if !ok || row.ForkOnly {
		return Workflow{}, ErrWorkflowNotFound
	}
	return row, nil
}

func (m *MemoryStore) FindWorkflowByID(_ context.Context, repositoryID, id string) (Workflow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, row := range m.workflows {
		if row.RepositoryID == repositoryID && row.ID == id && !row.ForkOnly {
			return row, nil
		}
	}
	return Workflow{}, ErrWorkflowNotFound
}

func (m *MemoryStore) EnqueueRunRequest(_ context.Context, request RunRequest) (RunRequest, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := request.WorkflowID + "\x00" + request.IdempotencyKey
	if existingID, ok := m.byKey[key]; ok {
		return m.requests[existingID], false, nil
	}
	if request.ID == "" {
		request.ID = uuid.NewString()
	}
	request.CreatedAt = request.CreatedAt.UTC()
	m.byKey[key] = request.ID
	m.requests[request.ID] = request
	run := Run{ID: uuid.NewString(), RunRequestID: request.ID, WorkflowID: request.WorkflowID, RepositoryID: request.RepositoryID, EventName: request.EventName, HeadSHA: request.HeadSHA, DefinitionSHA: request.DefinitionSHA, WorkflowPath: request.WorkflowPath, ForkNoSecrets: request.ForkNoSecrets, Status: "queued", CreatedAt: request.CreatedAt}
	m.runs[run.ID] = run
	if row, ok := m.workflowByIDLocked(request.WorkflowID); ok {
		jobs, err := scheduler.ExpandWithLimit(run.ID, row.Definition, request.MatrixJobLimit)
		if err != nil {
			run.Status = "failed"
			m.runs[run.ID] = run
			request.Status, request.RunID, request.PlanningError = "failed", run.ID, err.Error()
			m.requests[request.ID] = request
			return request, true, err
		}
		m.jobs[run.ID] = jobs
	}
	request.RunID, request.Status = run.ID, "created"
	m.requests[request.ID] = request
	return request, true, nil
}

func (m *MemoryStore) RequestCount() int { m.mu.Lock(); defer m.mu.Unlock(); return len(m.requests) }
func (m *MemoryStore) RunCount() int     { m.mu.Lock(); defer m.mu.Unlock(); return len(m.runs) }

func (m *MemoryStore) RecordEventFailure(_ context.Context, failure EventFailure) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := failure.RepositoryID + "\x00" + failure.EventName + "\x00" + failure.IdempotencyKey
	if _, exists := m.failures[key]; !exists {
		m.failures[key] = failure
	}
	return nil
}

func (m *MemoryStore) EventFailureCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.failures)
}

func (m *MemoryStore) EventFailures() []EventFailure {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]EventFailure, 0, len(m.failures))
	for _, failure := range m.failures {
		result = append(result, failure)
	}
	return result
}

func (m *MemoryStore) workflowByIDLocked(id string) (Workflow, bool) {
	for _, row := range m.workflows {
		if row.ID == id {
			return row, true
		}
	}
	return Workflow{}, false
}

// Jobs returns the materialized graph for a memory-backed run. It is intended
// for application tests and mirrors the durable rows created by PostgresStore.
func (m *MemoryStore) Jobs(runID string) []scheduler.Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]scheduler.Job(nil), m.jobs[runID]...)
}

// PostgresStore is the durable implementation used by the application. The
// unique request key is enforced in SQL, so two web processes can ingest the
// same delivery concurrently without double-creating a run.
type PostgresStore struct{ db *sql.DB }

func NewPostgresStore(db *sql.DB) *PostgresStore { return &PostgresStore{db: db} }

func (s *PostgresStore) SaveWorkflow(ctx context.Context, row Workflow) (Workflow, error) {
	if s == nil || s.db == nil {
		return Workflow{}, errors.New("actions database is not configured")
	}
	definition, err := json.Marshal(row.Definition)
	if err != nil {
		return Workflow{}, err
	}
	if row.ID == "" {
		row.ID = uuid.NewString()
	}
	err = s.db.QueryRowContext(ctx, `
		INSERT INTO workflows (id, repository_id, path, commit_sha, definition, enabled, created_at, fork_only)
		VALUES ($1, $2, $3, $4, $5::jsonb, $6, COALESCE($7, now()), $8)
		ON CONFLICT (repository_id, path, commit_sha) DO UPDATE SET fork_only = false
		    WHERE workflows.fork_only AND NOT EXCLUDED.fork_only
		RETURNING id::text, created_at, definition, enabled, fork_only`,
		row.ID, row.RepositoryID, row.Path, row.CommitSHA, definition, row.Enabled, row.CreatedAt, row.ForkOnly).
		Scan(&row.ID, &row.CreatedAt, &definition, &row.Enabled, &row.ForkOnly)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.db.QueryRowContext(ctx, `SELECT id::text, created_at, definition, enabled, fork_only FROM workflows WHERE repository_id = $1 AND path = $2 AND commit_sha = $3`, row.RepositoryID, row.Path, row.CommitSHA).
			Scan(&row.ID, &row.CreatedAt, &definition, &row.Enabled, &row.ForkOnly)
	}
	if err != nil {
		return Workflow{}, fmt.Errorf("save workflow: %w", err)
	}
	if err := json.Unmarshal(definition, &row.Definition); err != nil {
		return Workflow{}, fmt.Errorf("decode stored workflow: %w", err)
	}
	row.Definition.Path, row.Definition.CommitSHA = row.Path, row.CommitSHA
	return row, nil
}

func (s *PostgresStore) ListWorkflows(ctx context.Context, repositoryID string) ([]Workflow, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("actions database is not configured")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT ON (path) id::text, path, commit_sha, definition, enabled, created_at FROM workflows WHERE repository_id = $1 AND NOT fork_only ORDER BY path, created_at DESC, id DESC`, repositoryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]Workflow, 0)
	for rows.Next() {
		var row Workflow
		var definition []byte
		if err := rows.Scan(&row.ID, &row.Path, &row.CommitSHA, &definition, &row.Enabled, &row.CreatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(definition, &row.Definition); err != nil {
			return nil, err
		}
		row.RepositoryID = repositoryID
		result = append(result, row)
	}
	return result, rows.Err()
}

func (s *PostgresStore) FindWorkflow(ctx context.Context, repositoryID, path, sha string) (Workflow, error) {
	if s == nil || s.db == nil {
		return Workflow{}, errors.New("actions database is not configured")
	}
	var row Workflow
	var definition []byte
	err := s.db.QueryRowContext(ctx, `SELECT id::text, path, commit_sha, definition, enabled, created_at FROM workflows WHERE repository_id = $1 AND path = $2 AND commit_sha = $3 AND NOT fork_only`, repositoryID, path, sha).Scan(&row.ID, &row.Path, &row.CommitSHA, &definition, &row.Enabled, &row.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Workflow{}, ErrWorkflowNotFound
	}
	if err != nil {
		return Workflow{}, err
	}
	if err := json.Unmarshal(definition, &row.Definition); err != nil {
		return Workflow{}, err
	}
	row.RepositoryID = repositoryID
	return row, nil
}

func (s *PostgresStore) FindWorkflowByID(ctx context.Context, repositoryID, id string) (Workflow, error) {
	if s == nil || s.db == nil {
		return Workflow{}, errors.New("actions database is not configured")
	}
	var row Workflow
	var definition []byte
	err := s.db.QueryRowContext(ctx, `SELECT id::text, path, commit_sha, definition, enabled, created_at FROM workflows WHERE repository_id = $1 AND id = $2 AND NOT fork_only`, repositoryID, id).Scan(&row.ID, &row.Path, &row.CommitSHA, &definition, &row.Enabled, &row.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Workflow{}, ErrWorkflowNotFound
	}
	if err != nil {
		return Workflow{}, err
	}
	if err := json.Unmarshal(definition, &row.Definition); err != nil {
		return Workflow{}, err
	}
	row.RepositoryID = repositoryID
	return row, nil
}

func (s *PostgresStore) EnqueueRunRequest(ctx context.Context, request RunRequest) (RunRequest, bool, error) {
	if s == nil || s.db == nil {
		return RunRequest{}, false, errors.New("actions database is not configured")
	}
	if request.ID == "" {
		request.ID = uuid.NewString()
	}
	if len(request.Payload) == 0 {
		request.Payload = []byte("{}")
	}
	// Commit the request independently of run creation. A worker can resume
	// from a queued request if the process fails after this commit.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RunRequest{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var inserted bool
	err = tx.QueryRowContext(ctx, `
		INSERT INTO workflow_run_requests (id, workflow_id, repository_id, event_name, idempotency_key, actor_id, ref, head_sha, definition_sha, workflow_path, payload, fork_no_secrets, status, created_at)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, '')::uuid, $7, $8, $9, $10, $11::jsonb, $12, $13, COALESCE($14, now()))
		ON CONFLICT (workflow_id, idempotency_key) DO NOTHING
		RETURNING true`, request.ID, request.WorkflowID, request.RepositoryID, request.EventName, request.IdempotencyKey, request.ActorID, request.Ref, request.HeadSHA, request.DefinitionSHA, request.WorkflowPath, request.Payload, request.ForkNoSecrets, request.Status, request.CreatedAt).Scan(&inserted)
	if errors.Is(err, sql.ErrNoRows) {
		inserted = false
		if err := tx.QueryRowContext(ctx, `SELECT id::text, repository_id::text, event_name, COALESCE(actor_id::text, ''), COALESCE(ref, ''), COALESCE(head_sha, ''), definition_sha, workflow_path, payload, fork_no_secrets, status, created_at FROM workflow_run_requests WHERE workflow_id = $1 AND idempotency_key = $2`, request.WorkflowID, request.IdempotencyKey).Scan(&request.ID, &request.RepositoryID, &request.EventName, &request.ActorID, &request.Ref, &request.HeadSHA, &request.DefinitionSHA, &request.WorkflowPath, &request.Payload, &request.ForkNoSecrets, &request.Status, &request.CreatedAt); err != nil {
			return RunRequest{}, false, err
		}
	} else if err != nil {
		return RunRequest{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return RunRequest{}, false, err
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT id::text, repository_id::text, event_name, COALESCE(actor_id::text, ''), COALESCE(ref, ''), COALESCE(head_sha, ''), definition_sha, workflow_path, payload, fork_no_secrets, status, created_at
		FROM workflow_run_requests WHERE id = $1`, request.ID).Scan(&request.ID, &request.RepositoryID, &request.EventName, &request.ActorID, &request.Ref, &request.HeadSHA, &request.DefinitionSHA, &request.WorkflowPath, &request.Payload, &request.ForkNoSecrets, &request.Status, &request.CreatedAt); err != nil {
		return RunRequest{}, false, err
	}
	return s.createRun(ctx, request, inserted)
}

func (s *PostgresStore) RecordEventFailure(ctx context.Context, failure EventFailure) error {
	if s == nil || s.db == nil {
		return errors.New("actions database is not configured")
	}
	if failure.ID == "" {
		failure.ID = uuid.NewString()
	}
	if failure.CreatedAt.IsZero() {
		failure.CreatedAt = time.Now().UTC()
	}
	if len(failure.Payload) == 0 {
		failure.Payload = []byte("{}")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO workflow_event_failures
			(id, repository_id, event_name, idempotency_key, actor_id, ref, head_sha, payload, error, created_at)
		VALUES ($1, $2, $3, $4, NULLIF($5, '')::uuid, $6, $7, $8::jsonb, $9, $10)
		ON CONFLICT (repository_id, event_name, idempotency_key) DO NOTHING`,
		failure.ID, failure.RepositoryID, failure.EventName, failure.IdempotencyKey,
		failure.ActorID, failure.Ref, failure.HeadSHA, failure.Payload, failure.Error, failure.CreatedAt)
	return err
}

func (s *PostgresStore) createRun(ctx context.Context, request RunRequest, inserted bool) (RunRequest, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RunRequest{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, `
		INSERT INTO workflow_runs (id, run_request_id, workflow_id, repository_id, event_name, head_sha, definition_sha, workflow_path, fork_no_secrets, status, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'queued', COALESCE($10, now()))
		ON CONFLICT (run_request_id) DO NOTHING
		RETURNING id::text`, uuid.NewString(), request.ID, request.WorkflowID, request.RepositoryID, request.EventName, request.HeadSHA, request.DefinitionSHA, request.WorkflowPath, request.ForkNoSecrets, request.CreatedAt).Scan(&request.RunID)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `SELECT r.id::text, q.status, r.planning_error
			FROM workflow_runs r JOIN workflow_run_requests q ON q.id = r.run_request_id
			WHERE r.run_request_id = $1`, request.ID).Scan(&request.RunID, &request.Status, &request.PlanningError)
		if err != nil {
			return RunRequest{}, false, err
		}
		return request, inserted, tx.Commit()
	}
	if err != nil {
		return RunRequest{}, false, err
	}
	var definitionJSON []byte
	if err := tx.QueryRowContext(ctx, `SELECT definition FROM workflows WHERE id = $1`, request.WorkflowID).Scan(&definitionJSON); err != nil {
		return RunRequest{}, false, err
	}
	var definition workflow.Definition
	if err := json.Unmarshal(definitionJSON, &definition); err != nil {
		return RunRequest{}, false, fmt.Errorf("decode workflow definition for run expansion: %w", err)
	}
	jobs, err := scheduler.ExpandWithLimit(request.RunID, definition, request.MatrixJobLimit)
	if err != nil {
		request.Status, request.PlanningError = "failed", err.Error()
		if _, updateErr := tx.ExecContext(ctx, `UPDATE workflow_runs SET status = 'failed', planning_error = $2, completed_at = NOW() WHERE id = $1`, request.RunID, request.PlanningError); updateErr != nil {
			return RunRequest{}, false, updateErr
		}
		if _, updateErr := tx.ExecContext(ctx, `UPDATE workflow_run_requests SET status = 'failed' WHERE id = $1`, request.ID); updateErr != nil {
			return RunRequest{}, false, updateErr
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return RunRequest{}, false, commitErr
		}
		return request, inserted, err
	}
	if err := scheduler.NewPostgresStore(s.db).InsertJobsTx(ctx, tx, jobs); err != nil {
		// A storage failure rolls back the run and job rows. A retry can
		// materialize the durable request again.
		return RunRequest{}, false, err
	}
	if len(jobs) == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET status = 'skipped', completed_at = NOW() WHERE id = $1`, request.RunID); err != nil {
			return RunRequest{}, false, err
		}
	}
	request.Status = "created"
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_run_requests SET status = $2 WHERE id = $1`, request.ID, request.Status); err != nil {
		return RunRequest{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return RunRequest{}, false, err
	}
	return request, inserted, nil
}
