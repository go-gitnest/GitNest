package identity

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

const (
	maxSSHKeyBytes = 16 << 10
	maxSSHKeyTitle = 100
)

var (
	ErrInvalidSSHKey      = errors.New("enter one SSH public key in OpenSSH format")
	ErrInvalidSSHKeyTitle = errors.New("enter a title between 1 and 100 characters")
	ErrDuplicateSSHKey    = errors.New("this SSH key is already registered")
	ErrSSHKeyNotFound     = errors.New("the SSH key does not exist for this account")
)

// SSHKey is the public metadata and revocation state of an account credential.
type SSHKey struct {
	ID          string
	UserID      string
	Title       string
	Type        string
	Fingerprint string
	PublicKey   string
	CreatedAt   time.Time
	LastUsedAt  *time.Time
	RevokedAt   *time.Time
}

type sshKeyStore interface {
	CreateSSHKey(context.Context, SSHKey, audit.Event) (SSHKey, error)
	ListSSHKeys(context.Context, string) ([]SSHKey, error)
	RevokeSSHKey(context.Context, string, string, audit.Event) error
	CheckSSHKey(context.Context, string) error
	UseSSHKey(context.Context, string) (User, error)
}

// SSHKeyService manages the signed-in account's SSH credentials and resolves
// public keys presented by the SSH transport.
type SSHKeyService struct {
	store sshKeyStore
}

func NewSSHKeyService(store sshKeyStore) *SSHKeyService {
	return &SSHKeyService{store: store}
}

func (s *SSHKeyService) Register(ctx context.Context, actor User, title, publicKey string, request audit.RequestContext) (SSHKey, error) {
	if actor.ID == "" {
		return SSHKey{}, ErrInvalidCredentials
	}
	key, err := PrepareSSHKey(title, publicKey)
	if err != nil {
		return SSHKey{}, err
	}
	key.UserID = actor.ID
	return s.store.CreateSSHKey(ctx, key, sshKeyEvent(actor, key.ID, audit.ActionSSHKeyAdded, request))
}

// PrepareSSHKey validates and canonicalizes a public key for either account
// or repository registration.
func PrepareSSHKey(title, publicKey string) (SSHKey, error) {
	title = strings.TrimSpace(title)
	if title == "" || !utf8.ValidString(title) || utf8.RuneCountInString(title) > maxSSHKeyTitle || strings.ContainsFunc(title, unicode.IsControl) {
		return SSHKey{}, ErrInvalidSSHKeyTitle
	}
	parsed, err := parseSSHKey(publicKey)
	if err != nil {
		return SSHKey{}, err
	}
	return SSHKey{
		ID: newID(), Title: title, Type: parsed.Type(),
		Fingerprint: ssh.FingerprintSHA256(parsed), PublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(parsed))),
	}, nil
}

func parseSSHKey(value string) (ssh.PublicKey, error) {
	if len(value) > maxSSHKeyBytes {
		return nil, ErrInvalidSSHKey
	}
	line := strings.TrimSpace(value)
	if strings.ContainsAny(line, "\r\n\x00") {
		return nil, ErrInvalidSSHKey
	}
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil || len(options) != 0 || len(rest) != 0 {
		return nil, ErrInvalidSSHKey
	}
	// Options can carry restrictions GitNest would not enforce. Accept a bare
	// public key with an optional comment and store just the canonical key.
	separator := strings.IndexAny(line, " \t")
	if separator < 0 || line[:separator] != key.Type() || key.Type() == ssh.InsecureKeyAlgoDSA {
		return nil, ErrInvalidSSHKey
	}
	if _, certificate := key.(*ssh.Certificate); certificate {
		return nil, ErrInvalidSSHKey
	}
	return key, nil
}

func (s *SSHKeyService) List(ctx context.Context, actor User) ([]SSHKey, error) {
	if actor.ID == "" {
		return nil, ErrInvalidCredentials
	}
	return s.store.ListSSHKeys(ctx, actor.ID)
}

func (s *SSHKeyService) Revoke(ctx context.Context, actor User, id string, request audit.RequestContext) error {
	if actor.ID == "" {
		return ErrInvalidCredentials
	}
	keyID, err := uuid.Parse(id)
	if err != nil {
		return ErrSSHKeyNotFound
	}
	return s.store.RevokeSSHKey(ctx, actor.ID, keyID.String(), sshKeyEvent(actor, keyID.String(), audit.ActionSSHKeyRemoved, request))
}

// CheckSSHKey checks a key offer without recording an authentication.
func (s *SSHKeyService) CheckSSHKey(ctx context.Context, key ssh.PublicKey) error {
	return s.store.CheckSSHKey(ctx, ssh.FingerprintSHA256(key))
}

// UseSSHKey rechecks the key and records its use after SSH verifies the signature.
func (s *SSHKeyService) UseSSHKey(ctx context.Context, key ssh.PublicKey) (User, error) {
	return s.store.UseSSHKey(ctx, ssh.FingerprintSHA256(key))
}

func sshKeyEvent(actor User, keyID, action string, request audit.RequestContext) audit.Event {
	id, kind, address, agent := audit.Actor(actor.ID, actor.IsAdmin, request)
	return audit.Event{
		Action: action, ActorID: id, ActorKind: kind,
		ScopeType: audit.ScopeAccount, ScopeID: id, SubjectType: audit.SubjectSSHKey, SubjectID: keyID,
		SourceAddress: address, UserAgent: agent,
	}
}
