package webhooks

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/permission"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/go-gitnest/GitNest/internal/webhooks/event"
	"github.com/google/uuid"
)

const (
	ContentJSON = "application/json"
	ContentForm = "application/x-www-form-urlencoded"
)

var (
	ErrNotFound     = errors.New("webhook resource not found")
	ErrConflict     = errors.New("delivery is already queued")
	ErrUnknownEvent = errors.New("unknown webhook event")
)

const (
	EventRepository               = event.EventRepository
	EventPush                     = event.EventPush
	EventBranch                   = event.EventBranch
	EventTag                      = event.EventTag
	EventIssue                    = event.EventIssue
	EventIssueComment             = event.EventIssueComment
	EventPullRequest              = event.EventPullRequest
	EventPullRequestReview        = event.EventPullRequestReview
	EventRelease                  = event.EventRelease
	EventPackage                  = event.EventPackage
	EventWorkflowRun              = event.EventWorkflowRun
	EventDeploymentStatus         = event.EventDeploymentStatus
	EventMember                   = event.EventMember
	EventTeam                     = event.EventTeam
	EventInstallation             = event.EventInstallation
	EventInstallationRepositories = event.EventInstallationRepositories
)

func Catalogue() []event.EventDefinition      { return event.Catalogue() }
func ValidateEventNames(names []string) error { return event.ValidateEventNames(names) }

type ValidationError struct {
	Field, Message string
}

func (e ValidationError) Error() string { return e.Message }

// Scope names the sole repository, organization, or app owning a subscription.
type Scope struct {
	RepositoryID, OrganizationID, AppID string
}

// Actor is either a shared account principal or an app-authenticated request.
type Actor struct {
	Principal repository.Principal
	App       identity.AppAuthentication
}

type Event struct {
	ID             string
	Name           string
	Action         string
	ChangeKey      string
	RepositoryID   string
	OrganizationID string
	InstallationID string
	SenderID       string
	SenderAppID    string
	Payload        []byte
}

type Subscription struct {
	ID          string
	Scope       Scope
	TargetURL   string
	Events      []string
	Active      bool
	ContentType string
	LegacySHA1  bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type Configuration struct {
	URL         *string
	Events      *[]string
	Active      *bool
	ContentType *string
	LegacySHA1  *bool
}

type Created struct {
	Subscription Subscription
	Secret       string // Present only when the service generated a new secret.
}

// SecretCipher uses a distinct key for webhook signing secrets. The version and
// subscription ID are authenticated so ciphertext cannot move between hooks.
type SecretCipher struct{ aead cipher.AEAD }

func NewSecretCipher(instanceKey []byte) (*SecretCipher, error) {
	if len(instanceKey) == 0 {
		return nil, errors.New("webhook encryption key is missing")
	}
	key := sha256.Sum256(append([]byte("GitNest webhook secrets v1\x00"), instanceKey...))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &SecretCipher{aead: aead}, nil
}

func (c *SecretCipher) encrypt(id, secret string) []byte {
	return c.aead.Seal([]byte{1}, nil, []byte(secret), []byte("v1:"+id))
}

func (c *SecretCipher) decrypt(id string, ciphertext []byte) ([]byte, error) {
	if len(ciphertext) <= c.aead.Overhead() || ciphertext[0] != 1 {
		return nil, errors.New("invalid webhook secret envelope")
	}
	return c.aead.Open(nil, nil, ciphertext[1:], []byte("v1:"+id))
}

type Service struct {
	db           *sql.DB
	secrets      *SecretCipher
	repositories *repository.Service
	orgs         *organizations.Service
}

func NewService(db *sql.DB, secrets *SecretCipher, repositories *repository.Service, orgs *organizations.Service) *Service {
	return &Service{db: db, secrets: secrets, repositories: repositories, orgs: orgs}
}

func (s *Service) Create(ctx context.Context, actor Actor, scope Scope, in Configuration, secret string, req audit.RequestContext) (Created, error) {
	record, err := s.authorize(ctx, actor, scope, req)
	if err != nil {
		return Created{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Created{}, err
	}
	sub := Subscription{ID: id.String(), Scope: scope, Active: true, ContentType: ContentJSON}
	if err := configure(&sub, in); err != nil {
		return Created{}, err
	}
	var generated string
	if secret == "" {
		var random [32]byte
		if _, err := rand.Read(random[:]); err != nil {
			return Created{}, err
		}
		generated = "gn_whs_" + base64.RawURLEncoding.EncodeToString(random[:])
		secret = generated
	}
	if len(secret) > 1024 {
		return Created{}, ValidationError{"secret", "webhook secret must be at most 1024 bytes"}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Created{}, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `
		INSERT INTO webhook_subscriptions (id, repository_id, organization_id, app_id, target_url,
		                                   secret, events, active, content_type, legacy_sha1)
		VALUES ($1, NULLIF($2, '')::uuid, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, $5, $6, $7, $8, $9, $10)
		RETURNING created_at AS created_at, updated_at AS updated_at`, sub.ID, scope.RepositoryID, scope.OrganizationID,
		scope.AppID, sub.TargetURL, s.secrets.encrypt(sub.ID, secret), sub.Events, sub.Active, sub.ContentType, sub.LegacySHA1).
		Scan(&sub.CreatedAt, &sub.UpdatedAt)
	if err != nil {
		return Created{}, err
	}
	record.Action, record.SubjectID = audit.ActionWebhookCreated, sub.ID
	if err := audit.Record(ctx, tx, record); err != nil {
		return Created{}, err
	}
	if err := tx.Commit(); err != nil {
		return Created{}, err
	}
	return Created{Subscription: sub, Secret: generated}, nil
}

func configure(sub *Subscription, in Configuration) error {
	if in.URL != nil {
		sub.TargetURL = strings.TrimSpace(*in.URL)
	}
	if _, err := parseTarget(sub.TargetURL); err != nil {
		return err
	}
	if in.Events != nil {
		sub.Events = *in.Events
	}
	if err := event.ValidateEventNames(sub.Events); err != nil {
		return ValidationError{"events", err.Error()}
	}
	if in.ContentType != nil {
		sub.ContentType = *in.ContentType
	}
	switch sub.ContentType {
	case ContentJSON, "json":
		sub.ContentType = ContentJSON
	case ContentForm, "form":
		sub.ContentType = ContentForm
	default:
		return ValidationError{"content_type", "webhook content type must be json or form"}
	}
	if in.Active != nil {
		sub.Active = *in.Active
	}
	if in.LegacySHA1 != nil {
		sub.LegacySHA1 = *in.LegacySHA1
	}
	return nil
}

func parseTarget(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" || parsed.Opaque != "" {
		return nil, ValidationError{"url", "webhook URL must be an absolute HTTP or HTTPS address"}
	}
	return parsed, nil
}

const subscriptionColumns = `s.id AS subscription_id, COALESCE(s.repository_id::text, '') AS repository_id,
	COALESCE(s.organization_id::text, '') AS organization_id, COALESCE(s.app_id::text, '') AS app_id,
	s.target_url AS target_url, array_to_string(s.events, ',') AS events,
	s.active AS active, s.content_type AS content_type, s.legacy_sha1 AS legacy_sha1,
	s.created_at AS created_at, s.updated_at AS updated_at`

const scopeFilter = `(s.repository_id = NULLIF($1, '')::uuid OR s.organization_id = NULLIF($2, '')::uuid OR s.app_id = NULLIF($3, '')::uuid)`

func scanSubscription(row interface{ Scan(...any) error }) (Subscription, error) {
	var sub Subscription
	var events string
	err := row.Scan(&sub.ID, &sub.Scope.RepositoryID, &sub.Scope.OrganizationID, &sub.Scope.AppID, &sub.TargetURL,
		&events, &sub.Active, &sub.ContentType, &sub.LegacySHA1, &sub.CreatedAt, &sub.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Subscription{}, ErrNotFound
	}
	sub.Events = strings.Split(events, ",")
	return sub, err
}

func (s *Service) List(ctx context.Context, actor Actor, scope Scope, limit, offset int) ([]Subscription, int, error) {
	if _, err := s.authorize(ctx, actor, scope, audit.RequestContext{}); err != nil {
		return nil, 0, err
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) AS total FROM webhook_subscriptions AS s
		WHERE s.deleted_at IS NULL AND `+scopeFilter, scope.RepositoryID, scope.OrganizationID, scope.AppID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+subscriptionColumns+`
		FROM webhook_subscriptions AS s WHERE s.deleted_at IS NULL AND `+scopeFilter+`
		ORDER BY s.created_at DESC, s.id DESC LIMIT $4 OFFSET $5`,
		scope.RepositoryID, scope.OrganizationID, scope.AppID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := []Subscription{}
	for rows.Next() {
		sub, err := scanSubscription(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, sub)
	}
	return items, total, rows.Err()
}

func (s *Service) Get(ctx context.Context, actor Actor, scope Scope, id string) (Subscription, error) {
	if _, err := uuid.Parse(id); err != nil {
		return Subscription{}, ErrNotFound
	}
	sub, err := scanSubscription(s.db.QueryRowContext(ctx, `SELECT `+subscriptionColumns+`
		FROM webhook_subscriptions AS s WHERE s.id = $1 AND s.deleted_at IS NULL`, id))
	if err != nil {
		return Subscription{}, err
	}
	if scope != (Scope{}) && scope != sub.Scope {
		return Subscription{}, ErrNotFound
	}
	if _, err := s.authorize(ctx, actor, sub.Scope, audit.RequestContext{}); err != nil {
		return Subscription{}, err
	}
	return sub, nil
}

func (s *Service) Update(ctx context.Context, actor Actor, scope Scope, id string, in Configuration, req audit.RequestContext) (Subscription, error) {
	known, err := s.Get(ctx, actor, scope, id)
	if err != nil {
		return Subscription{}, err
	}
	record, err := s.authorize(ctx, actor, known.Scope, req)
	if err != nil {
		return Subscription{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Subscription{}, err
	}
	defer tx.Rollback()
	sub, err := scanSubscription(tx.QueryRowContext(ctx, `SELECT `+subscriptionColumns+`
		FROM webhook_subscriptions AS s WHERE s.id = $1 AND s.deleted_at IS NULL FOR UPDATE`, id))
	if err != nil {
		return Subscription{}, err
	}
	if err := configure(&sub, in); err != nil {
		return Subscription{}, err
	}
	err = tx.QueryRowContext(ctx, `UPDATE webhook_subscriptions SET target_url = $2, events = $3,
		active = $4, content_type = $5, legacy_sha1 = $6, updated_at = clock_timestamp()
		WHERE id = $1 RETURNING updated_at AS updated_at`,
		sub.ID, sub.TargetURL, sub.Events, sub.Active, sub.ContentType, sub.LegacySHA1).Scan(&sub.UpdatedAt)
	if err != nil {
		return Subscription{}, err
	}
	record.Action, record.SubjectID = audit.ActionWebhookUpdated, sub.ID
	if err := audit.Record(ctx, tx, record); err != nil {
		return Subscription{}, err
	}
	return sub, tx.Commit()
}

func (s *Service) Delete(ctx context.Context, actor Actor, scope Scope, id string, req audit.RequestContext) error {
	sub, err := s.Get(ctx, actor, scope, id)
	if err != nil {
		return err
	}
	record, err := s.authorize(ctx, actor, sub.Scope, req)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var deleted string
	err = tx.QueryRowContext(ctx, `UPDATE webhook_subscriptions SET active = false, deleted_at = clock_timestamp(),
		secret = ''::bytea WHERE id = $1 AND deleted_at IS NULL RETURNING id AS subscription_id`, id).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	record.Action, record.SubjectID = audit.ActionWebhookDeleted, sub.ID
	if err := audit.Record(ctx, tx, record); err != nil {
		return err
	}
	return tx.Commit()
}

// EnqueueTx is the domain-store seam. The caller owns the transaction and the
// event is committed or rolled back with its mutation.
func (s *Service) EnqueueTx(ctx context.Context, tx *sql.Tx, in Event) error {
	if _, ok := event.DefinitionForInternal(in.Name); !ok {
		return ErrUnknownEvent
	}
	if in.ChangeKey == "" {
		return errors.New("webhook event needs a change key")
	}
	return event.EnqueueJSON(ctx, tx, event.Occurrence{
		Name: in.Name, Action: in.Action, Key: in.ChangeKey, RepositoryID: in.RepositoryID,
		OrganizationID: in.OrganizationID, InstallationID: in.InstallationID,
		SenderID: in.SenderID, SenderAppID: in.SenderAppID,
	}, in.Payload)
}

func (s *Service) authorize(ctx context.Context, actor Actor, scope Scope, req audit.RequestContext) (audit.Event, error) {
	id, kind, address, agent := actor.Principal.AuditActor(req)
	record := audit.Event{ActorID: id, ActorKind: kind, SourceAddress: address, UserAgent: agent, SubjectType: "webhook_subscription"}
	switch {
	case scope.RepositoryID != "" && scope.OrganizationID == "" && scope.AppID == "":
		if actor.Principal.IsAnonymous() {
			return audit.Event{}, ErrNotFound
		}
		_, _, err := s.repositories.RequireResource(ctx, actor.Principal, scope.RepositoryID, permission.Administration, repository.LevelAdmin, repository.LevelAdmin)
		record.ScopeType, record.ScopeID = audit.ScopeRepository, scope.RepositoryID
		return record, err
	case scope.OrganizationID != "" && scope.RepositoryID == "" && scope.AppID == "":
		record.ScopeType, record.ScopeID = audit.ScopeOrganization, scope.OrganizationID
		return record, s.orgs.RequireOwner(ctx, actor.Principal, scope.OrganizationID)
	case scope.AppID != "" && scope.RepositoryID == "" && scope.OrganizationID == "":
		if actor.App.InternalID() != scope.AppID {
			return audit.Event{}, ErrNotFound
		}
		var org, user string
		err := s.db.QueryRowContext(ctx, `SELECT COALESCE(a.owner_org_id::text, '') AS owner_org_id,
			COALESCE(a.owner_user_id::text, '') AS owner_user_id FROM apps AS a WHERE a.id = $1`,
			scope.AppID).Scan(&org, &user)
		if errors.Is(err, sql.ErrNoRows) {
			return audit.Event{}, ErrNotFound
		}
		record.ActorID, record.ActorKind = "", audit.ActorGitHubApp
		record.ScopeType, record.ScopeID = audit.ScopeAccount, user
		if org != "" {
			record.ScopeType, record.ScopeID = audit.ScopeOrganization, org
		}
		return record, err
	default:
		return audit.Event{}, fmt.Errorf("%w: invalid scope", ErrNotFound)
	}
}
