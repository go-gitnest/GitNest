package actions

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-gitnest/GitNest/internal/permission"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

// SecretScope identifies the owner of a replayable Actions value. Exactly one
// scope ID must be present in a SecretTarget.
type SecretScope string

const (
	SecretScopeRepository   SecretScope = "repository"
	SecretScopeOrganization SecretScope = "organization"
	SecretScopeEnvironment  SecretScope = "environment"
)

var (
	ErrSecretKeyMissing        = errors.New("Actions secret encryption key is missing")
	ErrSecretKeyInvalid        = errors.New("Actions secret encryption key is invalid")
	ErrSecretEnvelope          = errors.New("invalid Actions secret envelope")
	ErrSecretNotFound          = errors.New("Actions secret not found")
	ErrSecretForbidden         = errors.New("not permitted to manage Actions secrets")
	ErrSecretInvalid           = errors.New("invalid Actions secret")
	ErrWorkflowTokenExpired    = errors.New("workflow token has expired")
	ErrWorkflowTokenRevoked    = errors.New("workflow token has been revoked")
	ErrWorkflowTokenInvalid    = errors.New("invalid workflow token")
	ErrWorkflowTokenRepository = errors.New("workflow token is scoped to another repository")
	ErrWorkflowPermission      = errors.New("workflow token permission denied")
)

// SecretTarget is a scope selector. The service rejects ambiguous targets so a
// value cannot accidentally be written into more than one namespace.
type SecretTarget struct {
	RepositoryID   string
	OrganizationID string
	EnvironmentID  string
}

func (t SecretTarget) scope() (SecretScope, string, error) {
	count := 0
	var scope SecretScope
	var id string
	if t.RepositoryID != "" {
		count++
		scope, id = SecretScopeRepository, t.RepositoryID
	}
	if t.OrganizationID != "" {
		count++
		scope, id = SecretScopeOrganization, t.OrganizationID
	}
	if t.EnvironmentID != "" {
		count++
		scope, id = SecretScopeEnvironment, t.EnvironmentID
	}
	if count != 1 {
		return "", "", fmt.Errorf("%w: exactly one scope is required", ErrSecretInvalid)
	}
	return scope, id, nil
}

type SecretInput struct {
	Actor repository.Principal
	SecretTarget
	Name  string
	Value string
}

type VariableInput struct {
	Actor repository.Principal
	SecretTarget
	Name  string
	Value string
}

// SecretMetadata and VariableMetadata deliberately contain no secret value.
// They are safe to use in API projections and audit records.
type SecretMetadata struct {
	ID             string      `json:"id"`
	Name           string      `json:"name"`
	Scope          SecretScope `json:"scope"`
	RepositoryID   string      `json:"repository_id,omitempty"`
	OrganizationID string      `json:"organization_id,omitempty"`
	EnvironmentID  string      `json:"environment_id,omitempty"`
	CreatedAt      time.Time   `json:"created_at"`
	UpdatedAt      time.Time   `json:"updated_at"`
}

type VariableMetadata struct {
	ID             string      `json:"id"`
	Name           string      `json:"name"`
	Scope          SecretScope `json:"scope"`
	RepositoryID   string      `json:"repository_id,omitempty"`
	OrganizationID string      `json:"organization_id,omitempty"`
	EnvironmentID  string      `json:"environment_id,omitempty"`
	Value          string      `json:"value"`
	CreatedAt      time.Time   `json:"created_at"`
	UpdatedAt      time.Time   `json:"updated_at"`
}

// SecretRow is the store representation. EncryptedValue is ciphertext only.
type SecretRow struct {
	SecretMetadata
	EncryptedValue []byte `json:"-"`
}

type VariableRow struct {
	VariableMetadata
}

type ActionSecretStore interface {
	FindSecret(context.Context, SecretTarget, string) (SecretRow, bool, error)
	UpsertSecret(context.Context, SecretRow) (SecretMetadata, error)
	ListSecretRows(context.Context, SecretTarget) ([]SecretRow, error)
	FindVariable(context.Context, SecretTarget, string) (VariableRow, bool, error)
	UpsertVariable(context.Context, VariableRow) (VariableMetadata, error)
	ListVariableRows(context.Context, SecretTarget) ([]VariableRow, error)
	OrganizationSecretOptIn(context.Context, string, string) (bool, error)
	SetOrganizationSecretOptIn(context.Context, string, string, bool) error
}

type environmentRepositoryChecker interface {
	EnvironmentBelongsToRepository(context.Context, string, string) (bool, error)
}

type environmentRepositoryResolver interface {
	EnvironmentRepository(context.Context, string) (string, error)
}

type organizationSecretAccess interface {
	RequireOwner(context.Context, repository.Principal, string) error
}

// SecretCipher is an AES-256-GCM envelope. The record ID and field name are
// authenticated as associated data, so ciphertext cannot be moved to another
// record and decrypted successfully.
type SecretCipher struct {
	aead cipher.AEAD
}

func NewSecretCipher(key []byte) (*SecretCipher, error) {
	if len(key) != 32 {
		return nil, ErrSecretKeyInvalid
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSecretKeyInvalid, err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSecretKeyInvalid, err)
	}
	return &SecretCipher{aead: aead}, nil
}

// NewSecretCipherFromString accepts a raw 32-byte key, a 64-character hex
// key, or a base64 key that decodes to exactly 32 bytes. Ambiguous passphrases
// are rejected rather than silently deriving a weak key.
func NewSecretCipherFromString(value string) (*SecretCipher, error) {
	if strings.TrimSpace(value) == "" {
		return nil, ErrSecretKeyMissing
	}
	if len(value) == 32 {
		return NewSecretCipher([]byte(value))
	}
	if decoded, err := hex.DecodeString(value); err == nil {
		return NewSecretCipher(decoded)
	}
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if decoded, err := encoding.DecodeString(value); err == nil {
			if cipher, cipherErr := NewSecretCipher(decoded); cipherErr == nil {
				return cipher, nil
			}
		}
	}
	return nil, ErrSecretKeyInvalid
}

func NewSecretCipherFromEnv() (*SecretCipher, error) {
	value, ok := os.LookupEnv("GITNEST_SECRET_KEY")
	if !ok || strings.TrimSpace(value) == "" {
		return nil, ErrSecretKeyMissing
	}
	return NewSecretCipherFromString(value)
}

func (c *SecretCipher) Encrypt(id, value string) ([]byte, error) {
	if c == nil || c.aead == nil {
		return nil, ErrSecretKeyMissing
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	sealed := c.aead.Seal(nil, nonce, []byte(value), []byte("v1:secrets:"+id+":value"))
	envelope := "v1:default:" + base64.RawURLEncoding.EncodeToString(nonce) + ":" + base64.RawURLEncoding.EncodeToString(sealed)
	return []byte(envelope), nil
}

func (c *SecretCipher) Decrypt(id string, envelope []byte) (string, error) {
	if c == nil || c.aead == nil {
		return "", ErrSecretKeyMissing
	}
	parts := strings.Split(string(envelope), ":")
	if len(parts) != 4 || parts[0] != "v1" || parts[1] == "" {
		return "", ErrSecretEnvelope
	}
	nonce, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(nonce) != c.aead.NonceSize() {
		return "", ErrSecretEnvelope
	}
	ciphertext, err := base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil || len(ciphertext) < c.aead.Overhead() {
		return "", ErrSecretEnvelope
	}
	plaintext, err := c.aead.Open(nil, nonce, ciphertext, []byte("v1:secrets:"+id+":value"))
	if err != nil {
		return "", ErrSecretEnvelope
	}
	return string(plaintext), nil
}

// JobSecretResolution is the only value-bearing projection. It is intended for
// the executor boundary and carries the exact allowlist that expr.Context uses.
type JobSecretResolution struct {
	Values    map[string]string `json:"-"`
	Allowlist map[string]bool
}

type SecretService struct {
	store         ActionSecretStore
	cipher        *SecretCipher
	keyErr        error
	repositories  repository.ResourceAccess
	organizations organizationSecretAccess
}

func NewSecretService(store ActionSecretStore, cipher *SecretCipher) *SecretService {
	return &SecretService{store: store, cipher: cipher}
}

func NewSecretServiceWithInstanceKey(store ActionSecretStore, value string) *SecretService {
	cipher, err := NewSecretCipherFromString(value)
	return &SecretService{store: store, cipher: cipher, keyErr: err}
}

func NewSecretsService(store ActionSecretStore, cipher *SecretCipher) *SecretService {
	return NewSecretService(store, cipher)
}

func NewActionSecretService(store ActionSecretStore, cipher *SecretCipher) *SecretService {
	return NewSecretService(store, cipher)
}

func NewDatabaseSecretService(db *sql.DB, key []byte) (*SecretService, error) {
	cipher, err := NewSecretCipher(key)
	if err != nil {
		return nil, err
	}
	return NewSecretService(NewPostgresActionSecretStore(db), cipher), nil
}

func (s *SecretService) WithAuthorization(repositoriesService repository.ResourceAccess, organizationsService organizationSecretAccess) *SecretService {
	s.repositories, s.organizations = repositoriesService, organizationsService
	return s
}

func (s *SecretService) WithRepositoryAuthorization(repositoriesService repository.ResourceAccess) *SecretService {
	s.repositories = repositoriesService
	return s
}

func validateSecretName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 255 {
		return fmt.Errorf("%w: name must contain 1 to 255 characters", ErrSecretInvalid)
	}
	return nil
}

func (s *SecretService) authorize(ctx context.Context, actor repository.Principal, target SecretTarget, write bool) error {
	if actor.IsAnonymous() {
		return ErrSecretForbidden
	}
	if target.RepositoryID != "" && s.repositories != nil {
		level := repository.LevelAdmin
		if !write {
			level = repository.LevelRead
		}
		_, _, err := s.repositories.RequireResource(ctx, actor, target.RepositoryID, permission.Actions, level, level)
		if err != nil {
			return ErrSecretForbidden
		}
		return nil
	}
	if target.EnvironmentID != "" && s.repositories != nil {
		resolver, ok := s.store.(environmentRepositoryResolver)
		if !ok {
			return ErrSecretForbidden
		}
		repositoryID, err := resolver.EnvironmentRepository(ctx, target.EnvironmentID)
		if err != nil || repositoryID == "" {
			return ErrSecretForbidden
		}
		level := repository.LevelAdmin
		if !write {
			level = repository.LevelRead
		}
		_, _, err = s.repositories.RequireResource(ctx, actor, repositoryID, permission.Actions, level, level)
		if err != nil {
			return ErrSecretForbidden
		}
		return nil
	}
	if target.OrganizationID != "" {
		if s.organizations == nil || s.organizations.RequireOwner(ctx, actor, target.OrganizationID) != nil {
			return ErrSecretForbidden
		}
		return nil
	}
	return ErrSecretForbidden
}

func (s *SecretService) PutSecret(ctx context.Context, in SecretInput) (SecretMetadata, error) {
	if s == nil || s.store == nil {
		return SecretMetadata{}, ErrSecretInvalid
	}
	if err := validateSecretName(in.Name); err != nil {
		return SecretMetadata{}, err
	}
	if err := s.authorize(ctx, in.Actor, in.SecretTarget, true); err != nil {
		return SecretMetadata{}, err
	}
	if s.keyErr != nil {
		return SecretMetadata{}, s.keyErr
	}
	if s.cipher == nil {
		return SecretMetadata{}, ErrSecretKeyMissing
	}
	scope, scopeID, err := in.SecretTarget.scope()
	if err != nil {
		return SecretMetadata{}, err
	}
	existing, found, err := s.store.FindSecret(ctx, in.SecretTarget, in.Name)
	if err != nil {
		return SecretMetadata{}, err
	}
	id := uuid.NewString()
	created := time.Now().UTC()
	if found {
		id, created = existing.ID, existing.CreatedAt
	}
	encrypted, err := s.cipher.Encrypt(id, in.Value)
	if err != nil {
		return SecretMetadata{}, err
	}
	metadata := SecretMetadata{ID: id, Name: in.Name, Scope: scope, CreatedAt: created, UpdatedAt: time.Now().UTC()}
	metadata = applyTargetMetadata(metadata, in.SecretTarget, scopeID)
	return s.store.UpsertSecret(ctx, SecretRow{SecretMetadata: metadata, EncryptedValue: encrypted})
}

func (s *SecretService) RotateSecret(ctx context.Context, in SecretInput) (SecretMetadata, error) {
	return s.PutSecret(ctx, in)
}

func (s *SecretService) CreateSecret(ctx context.Context, in SecretInput) (SecretMetadata, error) {
	return s.PutSecret(ctx, in)
}

func (s *SecretService) SetSecret(ctx context.Context, in SecretInput) (SecretMetadata, error) {
	return s.PutSecret(ctx, in)
}

func (s *SecretService) ListSecrets(ctx context.Context, actor repository.Principal, target SecretTarget) ([]SecretMetadata, error) {
	if err := s.authorize(ctx, actor, target, false); err != nil {
		return nil, err
	}
	rows, err := s.store.ListSecretRows(ctx, target)
	if err != nil {
		return nil, err
	}
	result := make([]SecretMetadata, 0, len(rows))
	for _, row := range rows {
		result = append(result, row.SecretMetadata)
	}
	return result, nil
}

func (s *SecretService) PutVariable(ctx context.Context, in VariableInput) (VariableMetadata, error) {
	if s == nil || s.store == nil {
		return VariableMetadata{}, ErrSecretInvalid
	}
	if err := validateSecretName(in.Name); err != nil {
		return VariableMetadata{}, err
	}
	if err := s.authorize(ctx, in.Actor, in.SecretTarget, true); err != nil {
		return VariableMetadata{}, err
	}
	scope, scopeID, err := in.SecretTarget.scope()
	if err != nil {
		return VariableMetadata{}, err
	}
	existing, found, err := s.store.FindVariable(ctx, in.SecretTarget, in.Name)
	if err != nil {
		return VariableMetadata{}, err
	}
	id := uuid.NewString()
	created := time.Now().UTC()
	if found {
		id, created = existing.ID, existing.CreatedAt
	}
	metadata := VariableMetadata{ID: id, Name: in.Name, Scope: scope, Value: in.Value, CreatedAt: created, UpdatedAt: time.Now().UTC()}
	metadata = applyVariableTargetMetadata(metadata, in.SecretTarget, scopeID)
	return s.store.UpsertVariable(ctx, VariableRow{VariableMetadata: metadata})
}

func (s *SecretService) ListVariables(ctx context.Context, actor repository.Principal, target SecretTarget) ([]VariableMetadata, error) {
	if err := s.authorize(ctx, actor, target, false); err != nil {
		return nil, err
	}
	rows, err := s.store.ListVariableRows(ctx, target)
	if err != nil {
		return nil, err
	}
	result := make([]VariableMetadata, 0, len(rows))
	for _, row := range rows {
		result = append(result, row.VariableMetadata)
	}
	return result, nil
}

func (s *SecretService) SetOrganizationOptIn(ctx context.Context, actor repository.Principal, repositoryID, organizationID string, enabled bool) error {
	if err := s.authorize(ctx, actor, SecretTarget{RepositoryID: repositoryID}, true); err != nil {
		return err
	}
	if s.repositories != nil {
		row, _, err := s.repositories.RequireResource(ctx, actor, repositoryID, permission.Actions, repository.LevelAdmin, repository.LevelAdmin)
		if err != nil || row.OrganizationID == "" || row.OrganizationID != organizationID ||
			s.organizations == nil || s.organizations.RequireOwner(ctx, actor, organizationID) != nil {
			return ErrSecretForbidden
		}
	}
	return s.store.SetOrganizationSecretOptIn(ctx, repositoryID, organizationID, enabled)
}

// ResolveForJob applies the fork and organization opt-in rules before decrypting
// anything. It returns only values selected for this repository and its named
// environment. The caller must pass Values and Allowlist straight to expr.
func (s *SecretService) ResolveForJob(ctx context.Context, repositoryID, organizationID, environmentID string, forkPullRequest bool) (JobSecretResolution, error) {
	result := JobSecretResolution{Values: map[string]string{}, Allowlist: map[string]bool{}}
	if forkPullRequest {
		return result, nil
	}
	if repositoryID == "" {
		return result, fmt.Errorf("%w: repository is required", ErrSecretInvalid)
	}
	merge := func(rows []SecretRow) error {
		for _, row := range rows {
			if s.keyErr != nil {
				return s.keyErr
			}
			value, err := s.cipher.Decrypt(row.ID, row.EncryptedValue)
			if err != nil {
				return err
			}
			result.Values[row.Name] = value
			result.Allowlist[row.Name] = true
		}
		return nil
	}
	if organizationID != "" {
		allowed, err := s.store.OrganizationSecretOptIn(ctx, repositoryID, organizationID)
		if err != nil {
			return JobSecretResolution{}, err
		}
		if allowed {
			rows, err := s.store.ListSecretRows(ctx, SecretTarget{OrganizationID: organizationID})
			if err != nil {
				return JobSecretResolution{}, err
			}
			if err := merge(rows); err != nil {
				return JobSecretResolution{}, err
			}
		}
	}
	rows, err := s.store.ListSecretRows(ctx, SecretTarget{RepositoryID: repositoryID})
	if err != nil {
		return JobSecretResolution{}, err
	}
	if err := merge(rows); err != nil {
		return JobSecretResolution{}, err
	}
	if environmentID != "" {
		checker, ok := s.store.(environmentRepositoryChecker)
		if !ok {
			return JobSecretResolution{}, ErrSecretForbidden
		}
		belongs, err := checker.EnvironmentBelongsToRepository(ctx, environmentID, repositoryID)
		if err != nil || !belongs {
			return JobSecretResolution{}, ErrSecretForbidden
		}
		rows, err := s.store.ListSecretRows(ctx, SecretTarget{EnvironmentID: environmentID})
		if err != nil {
			return JobSecretResolution{}, err
		}
		if err := merge(rows); err != nil {
			return JobSecretResolution{}, err
		}
	}
	return result, nil
}

func (s *SecretService) ResolveSecretsForJob(ctx context.Context, repositoryID, organizationID, environmentID string, forkPullRequest bool) (map[string]string, error) {
	resolved, err := s.ResolveForJob(ctx, repositoryID, organizationID, environmentID, forkPullRequest)
	return resolved.Values, err
}

func (s *SecretService) ResolveJobSecrets(ctx context.Context, repositoryID, organizationID, environmentID string, forkPullRequest bool) (JobSecretResolution, error) {
	return s.ResolveForJob(ctx, repositoryID, organizationID, environmentID, forkPullRequest)
}

// ResolveVariablesForJob uses the same scope precedence as secrets. Variables
// are not encrypted and are safe to pass to the expression context, but an
// organization variable still follows the repository's explicit opt-in.
func (s *SecretService) ResolveVariablesForJob(ctx context.Context, repositoryID, organizationID, environmentID string) (map[string]string, error) {
	result := map[string]string{}
	merge := func(rows []VariableRow) {
		for _, row := range rows {
			result[row.Name] = row.Value
		}
	}
	if organizationID != "" {
		allowed, err := s.store.OrganizationSecretOptIn(ctx, repositoryID, organizationID)
		if err != nil {
			return nil, err
		}
		if allowed {
			rows, err := s.store.ListVariableRows(ctx, SecretTarget{OrganizationID: organizationID})
			if err != nil {
				return nil, err
			}
			merge(rows)
		}
	}
	rows, err := s.store.ListVariableRows(ctx, SecretTarget{RepositoryID: repositoryID})
	if err != nil {
		return nil, err
	}
	merge(rows)
	if environmentID != "" {
		checker, ok := s.store.(environmentRepositoryChecker)
		if !ok {
			return nil, ErrSecretForbidden
		}
		belongs, err := checker.EnvironmentBelongsToRepository(ctx, environmentID, repositoryID)
		if err != nil || !belongs {
			return nil, ErrSecretForbidden
		}
		rows, err := s.store.ListVariableRows(ctx, SecretTarget{EnvironmentID: environmentID})
		if err != nil {
			return nil, err
		}
		merge(rows)
	}
	return result, nil
}

func applyTargetMetadata(metadata SecretMetadata, target SecretTarget, _ string) SecretMetadata {
	metadata.RepositoryID, metadata.OrganizationID, metadata.EnvironmentID = target.RepositoryID, target.OrganizationID, target.EnvironmentID
	return metadata
}

func applyVariableTargetMetadata(metadata VariableMetadata, target SecretTarget, _ string) VariableMetadata {
	metadata.RepositoryID, metadata.OrganizationID, metadata.EnvironmentID = target.RepositoryID, target.OrganizationID, target.EnvironmentID
	return metadata
}

// MemoryActionSecretStore is a concurrency-safe store used by application
// tests and by installations that have not enabled PostgreSQL-backed tests.
type MemoryActionSecretStore struct {
	mu           sync.Mutex
	secrets      map[string]SecretRow
	vars         map[string]VariableRow
	orgOptIn     map[string]bool
	environments map[string]string
}

func NewMemoryActionSecretStore() *MemoryActionSecretStore {
	return &MemoryActionSecretStore{secrets: map[string]SecretRow{}, vars: map[string]VariableRow{}, orgOptIn: map[string]bool{}, environments: map[string]string{}}
}

func NewMemorySecretStore() *MemoryActionSecretStore { return NewMemoryActionSecretStore() }

func targetKey(target SecretTarget, name string) string {
	scope, id, _ := target.scope()
	return string(scope) + "\x00" + id + "\x00" + name
}

func (m *MemoryActionSecretStore) FindSecret(_ context.Context, target SecretTarget, name string) (SecretRow, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.secrets[targetKey(target, name)]
	return row, ok, nil
}

func (m *MemoryActionSecretStore) UpsertSecret(_ context.Context, row SecretRow) (SecretMetadata, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.secrets[targetKey(SecretTarget{RepositoryID: row.RepositoryID, OrganizationID: row.OrganizationID, EnvironmentID: row.EnvironmentID}, row.Name)] = SecretRow{SecretMetadata: row.SecretMetadata, EncryptedValue: append([]byte(nil), row.EncryptedValue...)}
	return row.SecretMetadata, nil
}

func (m *MemoryActionSecretStore) ListSecretRows(_ context.Context, target SecretTarget) ([]SecretRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]SecretRow, 0)
	for _, row := range m.secrets {
		if row.RepositoryID == target.RepositoryID && row.OrganizationID == target.OrganizationID && row.EnvironmentID == target.EnvironmentID {
			row.EncryptedValue = append([]byte(nil), row.EncryptedValue...)
			result = append(result, row)
		}
	}
	return result, nil
}

func (m *MemoryActionSecretStore) FindVariable(_ context.Context, target SecretTarget, name string) (VariableRow, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.vars[targetKey(target, name)]
	return row, ok, nil
}

func (m *MemoryActionSecretStore) UpsertVariable(_ context.Context, row VariableRow) (VariableMetadata, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vars[targetKey(SecretTarget{RepositoryID: row.RepositoryID, OrganizationID: row.OrganizationID, EnvironmentID: row.EnvironmentID}, row.Name)] = row
	return row.VariableMetadata, nil
}

func (m *MemoryActionSecretStore) ListVariableRows(_ context.Context, target SecretTarget) ([]VariableRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]VariableRow, 0)
	for _, row := range m.vars {
		if row.RepositoryID == target.RepositoryID && row.OrganizationID == target.OrganizationID && row.EnvironmentID == target.EnvironmentID {
			result = append(result, row)
		}
	}
	return result, nil
}

func (m *MemoryActionSecretStore) OrganizationSecretOptIn(_ context.Context, repositoryID, organizationID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.orgOptIn[repositoryID+"\x00"+organizationID], nil
}

func (m *MemoryActionSecretStore) SetOrganizationSecretOptIn(_ context.Context, repositoryID, organizationID string, enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.orgOptIn[repositoryID+"\x00"+organizationID] = enabled
	return nil
}

func (m *MemoryActionSecretStore) EnvironmentBelongsToRepository(_ context.Context, environmentID, repositoryID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner, known := m.environments[environmentID]
	return known && owner == repositoryID, nil
}

func (m *MemoryActionSecretStore) EnvironmentRepository(_ context.Context, environmentID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.environments[environmentID], nil
}

func (m *MemoryActionSecretStore) SetEnvironmentRepository(environmentID, repositoryID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.environments[environmentID] = repositoryID
}

// PostgresActionSecretStore implements the same scope contract as the memory
// store. Queries select ciphertext only for internal resolution and metadata
// projections never include it.
type PostgresActionSecretStore struct{ db *sql.DB }

func NewPostgresActionSecretStore(db *sql.DB) *PostgresActionSecretStore {
	return &PostgresActionSecretStore{db: db}
}

func NewPostgresSecretStore(db *sql.DB) *PostgresActionSecretStore {
	return NewPostgresActionSecretStore(db)
}

func (s *PostgresActionSecretStore) FindSecret(ctx context.Context, target SecretTarget, name string) (SecretRow, bool, error) {
	if s == nil || s.db == nil {
		return SecretRow{}, false, ErrSecretInvalid
	}
	query, args, err := scopedQuery(`SELECT id::text, name, repository_id::text, organization_id::text, environment_id::text, encrypted_value, created_at, updated_at FROM secrets WHERE name = $1`, target, name)
	if err != nil {
		return SecretRow{}, false, err
	}
	var row SecretRow
	var repositoryID, organizationID, environmentID sql.NullString
	err = s.db.QueryRowContext(ctx, query, args...).Scan(&row.ID, &row.Name, &repositoryID, &organizationID, &environmentID, &row.EncryptedValue, &row.CreatedAt, &row.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return SecretRow{}, false, nil
	}
	if err != nil {
		return SecretRow{}, false, err
	}
	row.RepositoryID, row.OrganizationID, row.EnvironmentID = repositoryID.String, organizationID.String, environmentID.String
	row.Scope, _, _ = target.scope()
	return row, true, nil
}

func (s *PostgresActionSecretStore) UpsertSecret(ctx context.Context, row SecretRow) (SecretMetadata, error) {
	if s == nil || s.db == nil {
		return SecretMetadata{}, ErrSecretInvalid
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO secrets (id, name, repository_id, organization_id, environment_id, encrypted_value, created_at, updated_at)
		VALUES ($1, $2, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, NULLIF($5, '')::uuid, $6, COALESCE($7, NOW()), NOW())
		ON CONFLICT (id) DO UPDATE SET encrypted_value = EXCLUDED.encrypted_value, updated_at = NOW()`, row.ID, row.Name, row.RepositoryID, row.OrganizationID, row.EnvironmentID, row.EncryptedValue, row.CreatedAt)
	if err != nil {
		return SecretMetadata{}, err
	}
	return row.SecretMetadata, nil
}

func (s *PostgresActionSecretStore) ListSecretRows(ctx context.Context, target SecretTarget) ([]SecretRow, error) {
	if s == nil || s.db == nil {
		return nil, ErrSecretInvalid
	}
	query, args, err := scopedQuery(`SELECT id::text, name, repository_id::text, organization_id::text, environment_id::text, encrypted_value, created_at, updated_at FROM secrets WHERE TRUE`, target, "")
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]SecretRow, 0)
	for rows.Next() {
		var row SecretRow
		var repositoryID, organizationID, environmentID sql.NullString
		if err := rows.Scan(&row.ID, &row.Name, &repositoryID, &organizationID, &environmentID, &row.EncryptedValue, &row.CreatedAt, &row.UpdatedAt); err != nil {
			return nil, err
		}
		row.RepositoryID, row.OrganizationID, row.EnvironmentID = repositoryID.String, organizationID.String, environmentID.String
		row.Scope, _, _ = target.scope()
		result = append(result, row)
	}
	return result, rows.Err()
}

func (s *PostgresActionSecretStore) FindVariable(ctx context.Context, target SecretTarget, name string) (VariableRow, bool, error) {
	if s == nil || s.db == nil {
		return VariableRow{}, false, ErrSecretInvalid
	}
	query, args, err := scopedQuery(`SELECT id::text, name, value, repository_id::text, organization_id::text, environment_id::text, created_at, updated_at FROM variables WHERE name = $1`, target, name)
	if err != nil {
		return VariableRow{}, false, err
	}
	var row VariableRow
	var repositoryID, organizationID, environmentID sql.NullString
	err = s.db.QueryRowContext(ctx, query, args...).Scan(&row.ID, &row.Name, &row.Value, &repositoryID, &organizationID, &environmentID, &row.CreatedAt, &row.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return VariableRow{}, false, nil
	}
	if err != nil {
		return VariableRow{}, false, err
	}
	row.RepositoryID, row.OrganizationID, row.EnvironmentID = repositoryID.String, organizationID.String, environmentID.String
	row.Scope, _, _ = target.scope()
	return row, true, nil
}

func (s *PostgresActionSecretStore) UpsertVariable(ctx context.Context, row VariableRow) (VariableMetadata, error) {
	if s == nil || s.db == nil {
		return VariableMetadata{}, ErrSecretInvalid
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO variables (id, name, value, repository_id, organization_id, environment_id, created_at, updated_at)
		VALUES ($1, $2, $3, NULLIF($4, '')::uuid, NULLIF($5, '')::uuid, NULLIF($6, '')::uuid, COALESCE($7, NOW()), NOW())
		ON CONFLICT (id) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()`, row.ID, row.Name, row.Value, row.RepositoryID, row.OrganizationID, row.EnvironmentID, row.CreatedAt)
	if err != nil {
		return VariableMetadata{}, err
	}
	return row.VariableMetadata, nil
}

func (s *PostgresActionSecretStore) ListVariableRows(ctx context.Context, target SecretTarget) ([]VariableRow, error) {
	if s == nil || s.db == nil {
		return nil, ErrSecretInvalid
	}
	query, args, err := scopedQuery(`SELECT id::text, name, value, repository_id::text, organization_id::text, environment_id::text, created_at, updated_at FROM variables WHERE TRUE`, target, "")
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]VariableRow, 0)
	for rows.Next() {
		var row VariableRow
		var repositoryID, organizationID, environmentID sql.NullString
		if err := rows.Scan(&row.ID, &row.Name, &row.Value, &repositoryID, &organizationID, &environmentID, &row.CreatedAt, &row.UpdatedAt); err != nil {
			return nil, err
		}
		row.RepositoryID, row.OrganizationID, row.EnvironmentID = repositoryID.String, organizationID.String, environmentID.String
		row.Scope, _, _ = target.scope()
		result = append(result, row)
	}
	return result, rows.Err()
}

func (s *PostgresActionSecretStore) OrganizationSecretOptIn(ctx context.Context, repositoryID, organizationID string) (bool, error) {
	if s == nil || s.db == nil {
		return false, ErrSecretInvalid
	}
	var enabled bool
	err := s.db.QueryRowContext(ctx, `SELECT access.enabled FROM repository_action_secret_access AS access
		JOIN repositories AS repo ON repo.id = access.repository_id
		WHERE access.repository_id = $1 AND access.organization_id = $2 AND repo.organization_id = $2`, repositoryID, organizationID).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return enabled, err
}

func (s *PostgresActionSecretStore) EnvironmentBelongsToRepository(ctx context.Context, environmentID, repositoryID string) (bool, error) {
	if s == nil || s.db == nil {
		return false, ErrSecretInvalid
	}
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM environments WHERE id = $1 AND repository_id = $2)`, environmentID, repositoryID).Scan(&exists)
	return exists, err
}

func (s *PostgresActionSecretStore) EnvironmentRepository(ctx context.Context, environmentID string) (string, error) {
	if s == nil || s.db == nil {
		return "", ErrSecretInvalid
	}
	var repositoryID string
	err := s.db.QueryRowContext(ctx, `SELECT repository_id::text FROM environments WHERE id = $1`, environmentID).Scan(&repositoryID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrSecretNotFound
	}
	return repositoryID, err
}

func (s *PostgresActionSecretStore) SetOrganizationSecretOptIn(ctx context.Context, repositoryID, organizationID string, enabled bool) error {
	if s == nil || s.db == nil {
		return ErrSecretInvalid
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO repository_action_secret_access (repository_id, organization_id, enabled) VALUES ($1, $2, $3)
		ON CONFLICT (repository_id, organization_id) DO UPDATE SET enabled = EXCLUDED.enabled, updated_at = NOW()`, repositoryID, organizationID, enabled)
	return err
}

func scopedQuery(base string, target SecretTarget, name string) (string, []any, error) {
	if _, _, err := target.scope(); err != nil {
		return "", nil, err
	}
	args := []any{}
	if name != "" {
		args = append(args, name)
	}
	placeholder := len(args) + 1
	if target.RepositoryID != "" {
		base += fmt.Sprintf(" AND repository_id = $%d", placeholder)
		args = append(args, target.RepositoryID)
	}
	if target.OrganizationID != "" {
		base += fmt.Sprintf(" AND organization_id = $%d", placeholder)
		args = append(args, target.OrganizationID)
	}
	if target.EnvironmentID != "" {
		base += fmt.Sprintf(" AND environment_id = $%d", placeholder)
		args = append(args, target.EnvironmentID)
	}
	return base, args, nil
}
