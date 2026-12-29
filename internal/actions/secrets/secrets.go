// Package secrets exposes the Actions credential service through the package
// boundary used by runner integrations. The implementation lives in the
// parent actions package so run admission and secret resolution share one
// authorization path.
package secrets

import (
	"database/sql"

	"github.com/go-gitnest/GitNest/internal/actions"
)

type Scope = actions.SecretScope
type Target = actions.SecretTarget
type Input = actions.SecretInput
type VariableInput = actions.VariableInput
type Metadata = actions.SecretMetadata
type VariableMetadata = actions.VariableMetadata
type JobResolution = actions.JobSecretResolution
type Cipher = actions.SecretCipher
type Service = actions.SecretService
type MemoryStore = actions.MemoryActionSecretStore
type PostgresStore = actions.PostgresActionSecretStore

const (
	ScopeRepository   = actions.SecretScopeRepository
	ScopeOrganization = actions.SecretScopeOrganization
	ScopeEnvironment  = actions.SecretScopeEnvironment
)

var (
	ErrKeyMissing = actions.ErrSecretKeyMissing
	ErrKeyInvalid = actions.ErrSecretKeyInvalid
)

func NewCipher(key []byte) (*Cipher, error) { return actions.NewSecretCipher(key) }
func NewCipherFromEnv() (*Cipher, error)    { return actions.NewSecretCipherFromEnv() }
func NewService(store actions.ActionSecretStore, cipher *Cipher) *Service {
	return actions.NewSecretService(store, cipher)
}
func NewMemoryStore() *MemoryStore               { return actions.NewMemoryActionSecretStore() }
func NewPostgresStore(db *sql.DB) *PostgresStore { return actions.NewPostgresActionSecretStore(db) }
