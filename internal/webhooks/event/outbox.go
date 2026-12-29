package event

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// Change identifies one committed mutation. Use a domain row ID, version or
// audit ID as Key. Retrying the same mutation with its key does not fan out a
// second time, even if subscriptions have since changed.
type Occurrence struct {
	Name, Action, Key string
	RepositoryID      string
	OrganizationID    string
	InstallationID    string // Only for lifecycle events directed to their app.
	SenderID          string
	SenderAppID       string
}

// Enqueue writes one immutable event and its matching deliveries through the
// caller's transaction. Nothing reaches a receiver until that transaction
// commits. The owner snapshot prevents transfer from replaying old content
// across tenant boundaries.
func Enqueue(ctx context.Context, tx *sql.Tx, in Occurrence, payload any) error {
	definition, ok := definition(in.Name)
	if !ok || in.Key == "" || (len(definition.Actions) > 0 && !slices.Contains(definition.Actions, in.Action)) ||
		(len(definition.Actions) == 0 && in.Action != "") {
		return errors.New("invalid webhook occurrence")
	}
	envelope, ownerID, err := contextFor(ctx, tx, in)
	if err != nil {
		return err
	}
	if envelope.Organization != nil {
		in.OrganizationID = envelope.Organization.ID
	}
	body, err := json.Marshal(payload)
	if err != nil || len(body) < 2 || body[0] != '{' {
		return errors.New("webhook payload must be a JSON object")
	}
	common, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	body, err = appendObject(common, body)
	if err != nil {
		return err
	}
	body = RedactTokens(body)
	resource, err := eventResource(in.Name)
	if err != nil {
		return err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		WITH enqueued AS (
			INSERT INTO webhook_events (id, name, change_key, version, repository_id, owner_user_id,
			                            organization_id, installation_id, resource, payload)
			VALUES ($1, $2, $3, $4, NULLIF($5, '')::uuid, NULLIF($6, '')::uuid,
			        NULLIF($7, '')::uuid, NULLIF($8, '')::uuid, $9, $10)
			ON CONFLICT (name, change_key) DO NOTHING
			RETURNING *
		)
		INSERT INTO webhook_deliveries (id, subscription_id, event_id, installation_id, installation_number,
		                                installation_target, installation_target_id, content_type, legacy_sha1)
		SELECT gen_random_uuid(), s.id, e.id, i.id, i.installation_number,
		       CASE WHEN i.target_org_id IS NOT NULL THEN 'organization' WHEN i.id IS NOT NULL THEN 'user' END,
		       COALESCE(i.target_org_id, i.target_user_id), s.content_type, s.legacy_sha1
		FROM enqueued AS e
		JOIN webhook_subscriptions AS s ON e.name = ANY(s.events)`+RecipientJoins+`
		WHERE `+RecipientPredicate, id, in.Name, in.Key, definition.Version, in.RepositoryID, ownerID,
		in.OrganizationID, in.InstallationID, resource, body)
	if err != nil {
		return fmt.Errorf("enqueue webhook event: %w", err)
	}
	return nil
}

// EnqueueJSON is used by a domain payload builder that already serialized its
// body. The raw bytes are validated but not re-serialized before signing.
func EnqueueJSON(ctx context.Context, tx *sql.Tx, in Occurrence, payload []byte) error {
	if !json.Valid(payload) {
		return errors.New("webhook payload is not valid JSON")
	}
	return Enqueue(ctx, tx, in, json.RawMessage(payload))
}

// The same predicate runs at fan-out and immediately before a delivery is
// claimed. An app installation must still select the repository, target its
// current owner, and grant read for the event resource. Lifecycle events are
// explicitly addressed to the app, including removal and suspension.
const RecipientJoins = `
	LEFT JOIN repositories AS r ON r.id = e.repository_id
	LEFT JOIN apps AS a ON a.id = s.app_id
	LEFT JOIN app_installations AS i ON i.app_id = a.id AND (
	  i.id = e.installation_id OR (
	    e.installation_id IS NULL AND i.suspended_at IS NULL AND i.uninstalled_at IS NULL AND (
	      (r.id IS NULL AND i.target_org_id = e.organization_id) OR
	      (r.id IS NOT NULL AND r.organization_id IS NOT DISTINCT FROM i.target_org_id AND
	       (r.organization_id IS NOT NULL OR r.owner_id = i.target_user_id) AND EXISTS (
	           SELECT 1 FROM app_installation_repositories AS ir WHERE ir.installation_id = i.id AND ir.repository_id = r.id
	       ))
	    )
	  )
	)
`

const RecipientPredicate = `s.active AND s.deleted_at IS NULL AND e.name = ANY(s.events)
	AND (e.repository_id IS NULL OR (r.id IS NOT NULL AND r.organization_id IS NOT DISTINCT FROM e.organization_id
	  AND (r.organization_id IS NOT NULL OR r.owner_id IS NOT DISTINCT FROM e.owner_user_id)))
	AND ((e.installation_id IS NULL AND (s.repository_id = r.id OR s.organization_id = e.organization_id))
	   OR (i.id IS NOT NULL AND (e.installation_id IS NOT NULL OR a.permissions ->> e.resource IN ('read', 'write'))))`

func eventResource(name string) (string, error) {
	switch name {
	case EventRepository:
		return "metadata", nil
	case EventPush, EventBranch, EventTag, EventRelease, EventDeploymentStatus:
		return "contents", nil
	case EventIssue, EventIssueComment:
		return "issues", nil
	case EventPullRequest, EventPullRequestReview:
		return "pull_requests", nil
	case EventPackage:
		return "packages", nil
	case EventWorkflowRun:
		return "actions", nil
	case EventMember, EventTeam:
		return "organization", nil
	case EventInstallation, EventInstallationRepositories:
		return "metadata", nil
	default:
		return "", errors.New("unknown webhook event resource")
	}
}

func contextFor(ctx context.Context, tx *sql.Tx, change Occurrence) (envelope, string, error) {
	result := envelope{Action: change.Action}
	var ownerID string
	if change.RepositoryID != "" {
		repo := &Repository{ID: change.RepositoryID}
		var org Account
		err := tx.QueryRowContext(ctx, `
			SELECT r.name AS repository_name, r.visibility = 'private' AS private,
			       COALESCE(r.default_branch, '') AS default_branch, r.archived_at IS NOT NULL AS archived,
			       COALESCE(r.owner_id::text, '') AS owner_user_id, COALESCE(u.username, '') AS owner_login,
			       COALESCE(o.id::text, '') AS organization_id, COALESCE(o.login, '') AS organization_login
			FROM repositories AS r LEFT JOIN users AS u ON u.id = r.owner_id
			LEFT JOIN organizations AS o ON o.id = r.organization_id WHERE r.id = $1`, change.RepositoryID).
			Scan(&repo.Name, &repo.Private, &repo.DefaultBranch, &repo.Archived, &repo.Owner.ID, &repo.Owner.Login, &org.ID, &org.Login)
		if err != nil {
			return envelope{}, "", fmt.Errorf("read webhook repository context: %w", err)
		}
		ownerID = repo.Owner.ID
		if org.ID != "" {
			repo.Owner, result.Organization = org, &org
		}
		repo.FullName = repo.Owner.Login + "/" + repo.Name
		result.Repository = repo
	} else if change.OrganizationID != "" {
		org := &Account{ID: change.OrganizationID}
		if err := tx.QueryRowContext(ctx, `SELECT login FROM organizations WHERE id = $1`, org.ID).Scan(&org.Login); err != nil {
			return envelope{}, "", err
		}
		result.Organization = org
	}
	if change.SenderAppID != "" {
		result.Sender.ID = change.SenderAppID
		err := tx.QueryRowContext(ctx, `SELECT slug || '[bot]' AS login FROM apps WHERE id = $1`, change.SenderAppID).Scan(&result.Sender.Login)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return envelope{}, "", err
		}
	} else {
		var err error
		result.Sender, err = LoadAccount(ctx, tx, change.SenderID)
		if err != nil {
			return envelope{}, "", err
		}
	}
	if result.Sender.Login == "" {
		result.Sender.Login = "gitnest"
	}
	return result, ownerID, nil
}

func LoadAccount(ctx context.Context, tx *sql.Tx, id string) (Account, error) {
	if id == "" {
		return Account{}, nil
	}
	account := Account{ID: id}
	err := tx.QueryRowContext(ctx, `SELECT username AS login FROM users WHERE id = $1`, id).Scan(&account.Login)
	if errors.Is(err, sql.ErrNoRows) {
		return account, nil
	}
	return account, err
}

// AddInstallation completes the body for an ordinary app delivery. Lifecycle
// events already carry the full installation snapshot.
func AddInstallation(body []byte, id int64) ([]byte, error) {
	other, err := json.Marshal(struct {
		Installation Installation `json:"installation"`
	}{Installation{ID: id}})
	if err != nil {
		return nil, err
	}
	return appendObject(slices.Clone(body), other)
}

func appendObject(left, right []byte) ([]byte, error) {
	if len(left) < 2 || left[len(left)-1] != '}' || len(right) < 2 || right[0] != '{' {
		return nil, errors.New("invalid webhook payload object")
	}
	if len(right) == 2 {
		return left, nil
	}
	left[len(left)-1] = ','
	return append(left, right[1:]...), nil
}

var tokenWord = regexp.MustCompile(`[A-Za-z0-9_-]+`)

// RedactTokens removes GitNest opaque credentials that someone may paste into
// text fields. Git OIDs have different lengths and are preserved.
func RedactTokens(text []byte) []byte {
	return tokenWord.ReplaceAllFunc(text, func(word []byte) []byte {
		value := string(word)
		if len(value) == 43 || strings.HasPrefix(value, "gn_") && len(value) >= 43 ||
			strings.HasPrefix(value, "ghp_") || strings.HasPrefix(value, "github_pat_") {
			return []byte("[redacted]")
		}
		return word
	})
}
