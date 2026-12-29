package actions

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions/workflow"
	"github.com/google/uuid"
)

// WorkflowPermission is the read/write level of one GITHUB_TOKEN resource.
type WorkflowPermission string

const (
	WorkflowPermissionNone  WorkflowPermission = "none"
	WorkflowPermissionRead  WorkflowPermission = "read"
	WorkflowPermissionWrite WorkflowPermission = "write"
)

type WorkflowTokenPermissions map[string]WorkflowPermission

// WorkflowToken is the one-time response from minting. Token is never stored
// in a database. Value is an alias for callers that use credential terminology.
type WorkflowToken struct {
	ID            string                   `json:"id"`
	RunID         string                   `json:"run_id"`
	RepositoryID  string                   `json:"repository_id"`
	Token         string                   `json:"token,omitempty"`
	Value         string                   `json:"-"`
	Permissions   WorkflowTokenPermissions `json:"permissions"`
	ForkNoSecrets bool                     `json:"fork_no_secrets"`
	ExpiresAt     time.Time                `json:"expires_at"`
	RevokedAt     time.Time                `json:"revoked_at,omitempty"`
	CreatedAt     time.Time                `json:"created_at"`
}

type WorkflowTokenRecord struct {
	ID            string
	RunID         string
	RepositoryID  string
	TokenHash     []byte
	Permissions   WorkflowTokenPermissions
	ForkNoSecrets bool
	ExpiresAt     time.Time
	RevokedAt     time.Time
	CreatedAt     time.Time
	RunEnded      bool
}

type WorkflowTokenStore interface {
	SaveWorkflowToken(context.Context, WorkflowTokenRecord) error
	FindWorkflowToken(context.Context, []byte) (WorkflowTokenRecord, error)
	RevokeWorkflowToken(context.Context, string, time.Time) error
	ExpireWorkflowRun(context.Context, string, time.Time) error
}

type WorkflowTokenService struct {
	store WorkflowTokenStore
	now   func() time.Time
}

func NewWorkflowTokenService(store WorkflowTokenStore) *WorkflowTokenService {
	return &WorkflowTokenService{store: store, now: time.Now}
}

func NewTokenService(store WorkflowTokenStore) *WorkflowTokenService {
	return NewWorkflowTokenService(store)
}

func (s *WorkflowTokenService) WithClock(now func() time.Time) *WorkflowTokenService {
	if now != nil {
		s.now = now
	}
	return s
}

func (s *WorkflowTokenService) MintForRun(ctx context.Context, runID, repositoryID string, definition workflow.Definition, forkNoSecrets bool, runEnd time.Time) (WorkflowToken, error) {
	if s == nil || s.store == nil {
		return WorkflowToken{}, errors.New("workflow token store is not configured")
	}
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(repositoryID) == "" {
		return WorkflowToken{}, ErrWorkflowTokenInvalid
	}
	now := s.now().UTC()
	if !runEnd.After(now) {
		return WorkflowToken{}, fmt.Errorf("%w: a future expiration is required", ErrWorkflowTokenInvalid)
	}
	if store, ok := s.store.(*PostgresWorkflowTokenStore); ok {
		var err error
		definition, forkNoSecrets, err = store.runPolicy(ctx, runID, repositoryID)
		if err != nil {
			return WorkflowToken{}, err
		}
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return WorkflowToken{}, err
	}
	value := "gn_act_" + base64.RawURLEncoding.EncodeToString(raw[:])
	token := WorkflowToken{ID: uuid.NewString(), RunID: runID, RepositoryID: repositoryID, Token: value,
		Value: value, Permissions: permissionsForWorkflow(definition.Permissions, forkNoSecrets), ForkNoSecrets: forkNoSecrets,
		ExpiresAt: runEnd.UTC(), CreatedAt: now}
	record := WorkflowTokenRecord{ID: token.ID, RunID: runID, RepositoryID: repositoryID, TokenHash: tokenDigest(value),
		Permissions: token.Permissions, ForkNoSecrets: forkNoSecrets, ExpiresAt: token.ExpiresAt, CreatedAt: now}
	if err := s.store.SaveWorkflowToken(ctx, record); err != nil {
		return WorkflowToken{}, err
	}
	return token, nil
}

// Mint is the short form used when the caller has already chosen the run end.
func (s *WorkflowTokenService) Mint(ctx context.Context, runID, repositoryID string, definition workflow.Definition, forkNoSecrets bool, runEnd time.Time) (WorkflowToken, error) {
	return s.MintForRun(ctx, runID, repositoryID, definition, forkNoSecrets, runEnd)
}

func (s *WorkflowTokenService) MintWorkflowToken(ctx context.Context, runID, repositoryID string, definition workflow.Definition, forkNoSecrets bool, runEnd time.Time) (WorkflowToken, error) {
	return s.MintForRun(ctx, runID, repositoryID, definition, forkNoSecrets, runEnd)
}

func (s *WorkflowTokenService) MintForJob(ctx context.Context, runID, repositoryID string, definition workflow.Definition, job workflow.Job, forkNoSecrets bool, runEnd time.Time) (WorkflowToken, error) {
	if len(job.Permissions) > 0 {
		definition.Permissions = job.Permissions
	}
	return s.MintForRun(ctx, runID, repositoryID, definition, forkNoSecrets, runEnd)
}

func permissionsForWorkflow(requested workflow.Permissions, fork bool) WorkflowTokenPermissions {
	result := WorkflowTokenPermissions{"metadata": WorkflowPermissionRead}
	for _, resource := range workflowPermissionResources {
		if resource == "metadata" {
			continue
		}
		grant := WorkflowPermission(requested[resource])
		if grant == "" {
			switch {
			case requested == nil || requested["*"] == "read-all":
				grant = WorkflowPermissionRead
			case requested["*"] == "write-all":
				grant = WorkflowPermissionWrite
			}
		}
		if fork && grant == WorkflowPermissionWrite {
			grant = WorkflowPermissionRead
		}
		if grant == WorkflowPermissionRead || grant == WorkflowPermissionWrite {
			result[resource] = grant
		}
	}
	return result
}

var workflowPermissionResources = []string{
	"actions", "checks", "contents", "deployments", "discussions", "id-token", "issues",
	"metadata", "packages", "pages", "pull-requests", "security-events", "statuses",
}

func tokenPermissionAllows(granted, required WorkflowPermission) bool {
	if required == WorkflowPermissionNone {
		return true
	}
	return required == WorkflowPermissionWrite && granted == WorkflowPermissionWrite ||
		required == WorkflowPermissionRead && (granted == WorkflowPermissionWrite || granted == WorkflowPermissionRead)
}

// Authorize is the shared permission decision used by every runner-facing
// operation. Transport code passes the token value and never interprets the
// permissions map itself.
func (s *WorkflowTokenService) Authorize(ctx context.Context, tokenValue, repositoryID, resource string, required WorkflowPermission) (WorkflowToken, error) {
	if s == nil || s.store == nil || tokenValue == "" {
		return WorkflowToken{}, ErrWorkflowTokenInvalid
	}
	if strings.TrimSpace(repositoryID) == "" || strings.TrimSpace(resource) == "" {
		return WorkflowToken{}, ErrWorkflowTokenInvalid
	}
	record, err := s.authenticate(ctx, tokenValue)
	if err != nil {
		return WorkflowToken{}, err
	}
	if record.RepositoryID != repositoryID {
		return WorkflowToken{}, ErrWorkflowTokenRepository
	}
	granted := record.Permissions[resource]

	if !tokenPermissionAllows(granted, required) {
		return WorkflowToken{}, fmt.Errorf("%w: %s requires %s", ErrWorkflowPermission, resource, required)
	}
	return workflowTokenFromRecord(record), nil
}

func (s *WorkflowTokenService) Check(ctx context.Context, tokenValue, repositoryID, resource string, required WorkflowPermission) error {
	_, err := s.Authorize(ctx, tokenValue, repositoryID, resource, required)
	return err
}

func (s *WorkflowTokenService) AuthorizePermission(ctx context.Context, tokenValue, repositoryID, resource string, required WorkflowPermission) error {
	return s.Check(ctx, tokenValue, repositoryID, resource, required)
}

func (s *WorkflowTokenService) Validate(ctx context.Context, tokenValue, repositoryID string) (WorkflowToken, error) {
	if s == nil || s.store == nil || tokenValue == "" {
		return WorkflowToken{}, ErrWorkflowTokenInvalid
	}
	if strings.TrimSpace(repositoryID) == "" {
		return WorkflowToken{}, ErrWorkflowTokenInvalid
	}
	record, err := s.authenticate(ctx, tokenValue)
	if err != nil {
		return WorkflowToken{}, err
	}
	if record.RepositoryID != repositoryID {
		return WorkflowToken{}, ErrWorkflowTokenRepository
	}
	return workflowTokenFromRecord(record), nil
}

func (s *WorkflowTokenService) Revoke(ctx context.Context, tokenID string) error {
	if s == nil || s.store == nil {
		return ErrWorkflowTokenInvalid
	}
	return s.store.RevokeWorkflowToken(ctx, tokenID, s.now().UTC())
}

func (s *WorkflowTokenService) RevokeToken(ctx context.Context, tokenID string) error {
	return s.Revoke(ctx, tokenID)
}

func (s *WorkflowTokenService) EndRun(ctx context.Context, runID string) error {
	if s == nil || s.store == nil {
		return ErrWorkflowTokenInvalid
	}
	return s.store.ExpireWorkflowRun(ctx, runID, s.now().UTC())
}

func tokenDigest(value string) []byte {
	digest := sha256.Sum256([]byte(value))
	return digest[:]
}

func (s *WorkflowTokenService) authenticate(ctx context.Context, tokenValue string) (WorkflowTokenRecord, error) {
	hash := tokenDigest(tokenValue)
	record, err := s.store.FindWorkflowToken(ctx, hash)
	if err != nil {
		return WorkflowTokenRecord{}, err
	}
	now := s.now().UTC()
	if !record.RevokedAt.IsZero() {
		return WorkflowTokenRecord{}, ErrWorkflowTokenRevoked
	}
	if record.RunEnded || !record.ExpiresAt.After(now) {
		return WorkflowTokenRecord{}, ErrWorkflowTokenExpired
	}
	if subtle.ConstantTimeCompare(record.TokenHash, hash) != 1 {
		return WorkflowTokenRecord{}, ErrWorkflowTokenInvalid
	}
	return record, nil
}

func workflowTokenFromRecord(record WorkflowTokenRecord) WorkflowToken {
	return WorkflowToken{ID: record.ID, RunID: record.RunID, RepositoryID: record.RepositoryID,
		Permissions: record.Permissions, ForkNoSecrets: record.ForkNoSecrets, ExpiresAt: record.ExpiresAt,
		RevokedAt: record.RevokedAt, CreatedAt: record.CreatedAt}
}

type MemoryWorkflowTokenStore struct {
	mu     sync.Mutex
	byHash map[string]WorkflowTokenRecord
	byID   map[string]string
}

func NewMemoryWorkflowTokenStore() *MemoryWorkflowTokenStore {
	return &MemoryWorkflowTokenStore{byHash: map[string]WorkflowTokenRecord{}, byID: map[string]string{}}
}

func NewMemoryTokenStore() *MemoryWorkflowTokenStore { return NewMemoryWorkflowTokenStore() }

func (m *MemoryWorkflowTokenStore) SaveWorkflowToken(_ context.Context, record WorkflowTokenRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := string(record.TokenHash)
	if _, exists := m.byHash[key]; exists {
		return ErrWorkflowTokenInvalid
	}
	record.TokenHash = append([]byte(nil), record.TokenHash...)
	record.Permissions = cloneWorkflowPermissions(record.Permissions)
	m.byHash[key] = record
	m.byID[record.ID] = key
	return nil
}

func (m *MemoryWorkflowTokenStore) FindWorkflowToken(_ context.Context, hash []byte) (WorkflowTokenRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.byHash[string(hash)]
	if !ok {
		return WorkflowTokenRecord{}, ErrWorkflowTokenInvalid
	}
	record.TokenHash = append([]byte(nil), record.TokenHash...)
	record.Permissions = cloneWorkflowPermissions(record.Permissions)
	return record, nil
}

func (m *MemoryWorkflowTokenStore) RevokeWorkflowToken(_ context.Context, id string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key, ok := m.byID[id]
	if !ok {
		return ErrWorkflowTokenInvalid
	}
	record := m.byHash[key]
	record.RevokedAt = now.UTC()
	m.byHash[key] = record
	return nil
}

func (m *MemoryWorkflowTokenStore) ExpireWorkflowRun(_ context.Context, runID string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, record := range m.byHash {
		if record.RunID == runID && record.ExpiresAt.After(now) {
			record.ExpiresAt = now.UTC()
			m.byHash[key] = record
		}
	}
	return nil
}

func cloneWorkflowPermissions(value WorkflowTokenPermissions) WorkflowTokenPermissions {
	result := make(WorkflowTokenPermissions, len(value))
	for key, item := range value {
		result[key] = item
	}
	return result
}

type PostgresWorkflowTokenStore struct{ db *sql.DB }

func NewPostgresWorkflowTokenStore(db *sql.DB) *PostgresWorkflowTokenStore {
	return &PostgresWorkflowTokenStore{db: db}
}

func NewPostgresTokenStore(db *sql.DB) *PostgresWorkflowTokenStore {
	return NewPostgresWorkflowTokenStore(db)
}

// The token expires when the final job finishes, even before the run status
// projection has been updated.
const activeTokenRun = `r.status IN ('queued', 'in_progress') AND r.completed_at IS NULL
	AND EXISTS (SELECT 1 FROM workflow_jobs j WHERE j.run_id = r.id AND j.state IN ('queued', 'in_progress'))`

func (s *PostgresWorkflowTokenStore) runPolicy(ctx context.Context, runID, repositoryID string) (workflow.Definition, bool, error) {
	var definition workflow.Definition
	var raw []byte
	var repoID string
	var fork, active bool
	err := s.db.QueryRowContext(ctx, `SELECT r.repository_id::text, r.fork_no_secrets, w.definition, (`+activeTokenRun+`)
		FROM workflow_runs r JOIN workflows w ON w.id = r.workflow_id AND w.repository_id = r.repository_id
		WHERE r.id = $1`, runID).Scan(&repoID, &fork, &raw, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return definition, false, ErrWorkflowTokenInvalid
	}
	if err != nil {
		return definition, false, err
	}
	if repoID != repositoryID {
		return definition, false, ErrWorkflowTokenRepository
	}
	if !active {
		return definition, false, ErrWorkflowTokenExpired
	}
	err = json.Unmarshal(raw, &definition)
	return definition, fork, err
}

func (s *PostgresWorkflowTokenStore) SaveWorkflowToken(ctx context.Context, record WorkflowTokenRecord) error {
	if s == nil || s.db == nil {
		return ErrWorkflowTokenInvalid
	}
	permissions, err := json.Marshal(record.Permissions)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO workflow_tokens (id, run_id, repository_id, token_hash, permissions, fork_no_secrets, expires_at, created_at)
		SELECT $1, r.id, r.repository_id, $4, $5::jsonb, r.fork_no_secrets, $7, $8 FROM workflow_runs r
		WHERE r.id = $2 AND r.repository_id = $3 AND r.fork_no_secrets = $6 AND (`+activeTokenRun+`)
		ON CONFLICT (run_id) DO NOTHING`, record.ID, record.RunID, record.RepositoryID, record.TokenHash, permissions, record.ForkNoSecrets, record.ExpiresAt, record.CreatedAt)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrWorkflowTokenInvalid
	}
	return nil
}

func (s *PostgresWorkflowTokenStore) FindWorkflowToken(ctx context.Context, hash []byte) (WorkflowTokenRecord, error) {
	if s == nil || s.db == nil {
		return WorkflowTokenRecord{}, ErrWorkflowTokenInvalid
	}
	var record WorkflowTokenRecord
	var permissions []byte
	var revoked sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT t.id::text, t.run_id::text, t.repository_id::text, t.token_hash, t.permissions,
		r.fork_no_secrets, t.expires_at, t.revoked_at, t.created_at, NOT (`+activeTokenRun+`)
		FROM workflow_tokens t JOIN workflow_runs r ON r.id = t.run_id AND r.repository_id = t.repository_id
		WHERE t.token_hash = $1`, hash).Scan(&record.ID, &record.RunID, &record.RepositoryID, &record.TokenHash, &permissions,
		&record.ForkNoSecrets, &record.ExpiresAt, &revoked, &record.CreatedAt, &record.RunEnded)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkflowTokenRecord{}, ErrWorkflowTokenInvalid
	}
	if err != nil {
		return WorkflowTokenRecord{}, err
	}
	if revoked.Valid {
		record.RevokedAt = revoked.Time
	}
	if err := json.Unmarshal(permissions, &record.Permissions); err != nil {
		return WorkflowTokenRecord{}, err
	}
	return record, nil
}

func (s *PostgresWorkflowTokenStore) RevokeWorkflowToken(ctx context.Context, id string, now time.Time) error {
	if s == nil || s.db == nil {
		return ErrWorkflowTokenInvalid
	}
	result, err := s.db.ExecContext(ctx, `UPDATE workflow_tokens SET revoked_at = COALESCE(revoked_at, $2) WHERE id = $1`, id, now.UTC())
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrWorkflowTokenInvalid
	}
	return nil
}

func (s *PostgresWorkflowTokenStore) ExpireWorkflowRun(ctx context.Context, runID string, now time.Time) error {
	if s == nil || s.db == nil {
		return ErrWorkflowTokenInvalid
	}
	_, err := s.db.ExecContext(ctx, `UPDATE workflow_tokens SET expires_at = LEAST(expires_at, $2) WHERE run_id = $1`, runID, now.UTC())
	return err
}
