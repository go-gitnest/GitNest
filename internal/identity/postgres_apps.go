package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	webhookevent "github.com/go-gitnest/GitNest/internal/webhooks/event"
	"github.com/jackc/pgx/v5/pgconn"
)

type credentialQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type credentialOwner struct {
	userID string
	orgID  string
	login  string
}

func activeUserOwner(ctx context.Context, db credentialQueryer, userID string) (credentialOwner, error) {
	owner := credentialOwner{userID: userID}
	err := db.QueryRowContext(ctx, `SELECT username FROM users
		WHERE id = $1 AND status = 'active' AND machine_organization_id IS NULL FOR SHARE`, userID).Scan(&owner.login)
	if errors.Is(err, sql.ErrNoRows) {
		return credentialOwner{}, ErrInteractiveRequired
	}
	return owner, err
}

func ownedOrganization(ctx context.Context, db credentialQueryer, login, userID string) (credentialOwner, error) {
	var owner credentialOwner
	err := db.QueryRowContext(ctx, `
		SELECT o.id, o.login FROM organizations o
		JOIN organization_members m ON m.organization_id = o.id
		JOIN users u ON u.id = m.user_id
		WHERE o.login_folded = $1 AND m.user_id = $2 AND m.role = 'owner' AND u.status = 'active'
		FOR SHARE OF m, u`, FoldName(strings.TrimSpace(login)), userID).Scan(&owner.orgID, &owner.login)
	if errors.Is(err, sql.ErrNoRows) {
		return credentialOwner{}, ErrAppForbidden
	}
	return owner, err
}

func (s *PostgresStore) organizationOwnerID(ctx context.Context, org, userID string) (string, error) {
	owner, err := ownedOrganization(ctx, s.db, org, userID)
	return owner.orgID, err
}

func appOwner(ctx context.Context, tx *sql.Tx, actor User, org string) (credentialOwner, error) {
	if org == "" {
		return activeUserOwner(ctx, tx, actor.ID)
	}
	return ownedOrganization(ctx, tx, org, actor.ID)
}

func (s *PostgresStore) RegisterGitHubApp(ctx context.Context, actor User, org string, app GitHubApp, secretHash, publicKey []byte, request audit.RequestContext) (GitHubApp, error) {
	id, keyID := newID(), newID()
	permissions, err := json.Marshal(app.Permissions)
	if err != nil {
		return GitHubApp{}, err
	}
	err = s.credentialTransaction(ctx, func(tx *sql.Tx) error {
		owner, err := appOwner(ctx, tx, actor, org)
		if err != nil {
			return err
		}
		app.OwnerLogin, app.OwnerIsOrg = owner.login, owner.orgID != ""
		err = tx.QueryRowContext(ctx, `
			INSERT INTO apps (id, owner_user_id, owner_org_id, slug, name, description, homepage_url, client_id, client_secret_hash, permissions)
			VALUES ($1, NULLIF($2, '')::uuid, NULLIF($3, '')::uuid, $4, $5, NULLIF($6, ''), $7, $8, $9, $10::jsonb)
			RETURNING app_number, created_at`, id, owner.userID, owner.orgID, app.Slug, app.Name, app.Description,
			app.HomepageURL, app.ClientID, secretHash, permissions).Scan(&app.ID, &app.CreatedAt)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "apps_slug_key" {
			return ErrAppSlugTaken
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO app_public_keys (id, app_id, public_key) VALUES ($1, $2, $3)", keyID, id, publicKey); err != nil {
			return err
		}
		event := ownerCredentialEvent(actor, owner, request, audit.ActionAppCreated, "app", id, map[string]any{"permissions": app.Permissions})
		if err := audit.Record(ctx, tx, event); err != nil {
			return err
		}
		event.Action, event.SubjectType, event.SubjectID = audit.ActionAppPrivateKeyGenerated, "app_private_key", keyID
		event.Detail = map[string]any{"app_id": id}
		return audit.Record(ctx, tx, event)
	})
	return app, err
}

func (s *PostgresStore) FindGitHubApp(ctx context.Context, slug, issuer string) (GitHubApp, string, []byte, error) {
	if slug == "" && issuer == "" {
		return GitHubApp{}, "", nil, ErrAppNotFound
	}
	number, _ := strconv.ParseInt(issuer, 10, 64)
	var app GitHubApp
	var id string
	var permissions, key []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT a.id, a.app_number, a.slug, a.name, COALESCE(a.description, '') AS description,
		       a.homepage_url, COALESCE(u.username, o.login) AS owner_login, (o.id IS NOT NULL) AS owner_is_org,
		       a.client_id, a.permissions, a.created_at, k.public_key
		FROM apps a
		LEFT JOIN users u ON u.id = a.owner_user_id
		LEFT JOIN organizations o ON o.id = a.owner_org_id
		JOIN app_public_keys k ON k.app_id = a.id AND k.revoked_at IS NULL
		WHERE (a.slug = $1 OR a.client_id = $2 OR a.app_number = $3)
		  AND (o.id IS NOT NULL OR u.status = 'active')`, slug, issuer, number).
		Scan(&id, &app.ID, &app.Slug, &app.Name, &app.Description, &app.HomepageURL, &app.OwnerLogin,
			&app.OwnerIsOrg, &app.ClientID, &permissions, &app.CreatedAt, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return GitHubApp{}, "", nil, ErrAppNotFound
	}
	if err != nil {
		return GitHubApp{}, "", nil, err
	}
	if err := json.Unmarshal(permissions, &app.Permissions); err != nil {
		return GitHubApp{}, "", nil, err
	}
	return app, id, key, nil
}

type installRecord struct {
	Installation
	id, appID      string
	owner          credentialOwner
	suspendedByApp bool
}

func (s *PostgresStore) InstallGitHubApp(ctx context.Context, actor User, appID string, number int64, input InstallAppInput, request audit.RequestContext) (Installation, error) {
	item := Installation{AppID: number}
	err := s.credentialTransaction(ctx, func(tx *sql.Tx) error {
		owner, err := appOwner(ctx, tx, actor, input.Organization)
		if err != nil {
			return err
		}
		repos, names, err := repositoriesForInstallation(ctx, tx, owner, input.RepositoryNames)
		if err != nil {
			return err
		}
		id := newID()
		err = tx.QueryRowContext(ctx, `
			INSERT INTO app_installations (id, app_id, target_user_id, target_org_id)
			VALUES ($1, $2, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid)
			RETURNING installation_number, created_at`, id, appID, owner.userID, owner.orgID).Scan(&item.ID, &item.CreatedAt)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrInstallationAlreadyLive
		}
		if err != nil {
			return err
		}
		if err := setInstallationRepositories(ctx, tx, id, repos); err != nil {
			return err
		}
		item.TargetLogin, item.TargetIsOrg, item.RepositoryNames = owner.login, owner.orgID != "", names
		record := ownerCredentialEvent(actor, owner, request, audit.ActionAppInstalled, "installation", id,
			map[string]any{"app_id": appID, "repository_ids": repos})
		if err := audit.Record(ctx, tx, record); err != nil {
			return err
		}
		return webhookevent.Enqueue(ctx, tx, webhookevent.Occurrence{Name: webhookevent.EventInstallation,
			Action: "created", Key: id, InstallationID: id, SenderID: actor.ID, SenderAppID: appID},
			webhookevent.InstallationPayload{Installation: webhookevent.Installation{ID: item.ID}, Repositories: installationRepositories(repos)})
	})
	return item, err
}

const installationProjection = `
	SELECT i.id, i.installation_number, a.id, a.app_number,
	       COALESCE(i.target_user_id::text, '') AS target_user_id,
	       COALESCE(i.target_org_id::text, '') AS target_org_id,
	       COALESCE(u.username, o.login) AS target_login, i.created_at, i.suspended_at, i.suspended_by_app
	FROM app_installations i JOIN apps a ON a.id = i.app_id
	LEFT JOIN users u ON u.id = i.target_user_id
	LEFT JOIN organizations o ON o.id = i.target_org_id
	WHERE i.uninstalled_at IS NULL`

func scanInstallation(row interface{ Scan(...any) error }) (installRecord, error) {
	var found installRecord
	var suspended sql.NullTime
	err := row.Scan(&found.id, &found.ID, &found.appID, &found.AppID, &found.owner.userID,
		&found.owner.orgID, &found.owner.login, &found.CreatedAt, &suspended, &found.suspendedByApp)
	if errors.Is(err, sql.ErrNoRows) {
		return installRecord{}, ErrInstallationNotFound
	}
	found.TargetLogin, found.TargetIsOrg = found.owner.login, found.owner.orgID != ""
	found.SuspendedAt = timeOrNil(suspended)
	return found, err
}

func (s *PostgresStore) FindInstallation(ctx context.Context, id int64) (installRecord, error) {
	return scanInstallation(s.db.QueryRowContext(ctx, installationProjection+" AND i.installation_number = $1", id))
}

func (s *PostgresStore) ListAppInstallations(ctx context.Context, appID string) ([]Installation, error) {
	rows, err := s.db.QueryContext(ctx, installationProjection+" AND i.app_id = $1 ORDER BY i.installation_number", appID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []Installation{}
	for rows.Next() {
		item, err := scanInstallation(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item.Installation)
	}
	return items, rows.Err()
}

func (s *PostgresStore) ManageInstallation(ctx context.Context, actor User, appID string, number int64, change InstallationChange, names []string, request audit.RequestContext) (Installation, error) {
	var result Installation
	err := s.credentialTransaction(ctx, func(tx *sql.Tx) error {
		item, err := lockInstallation(ctx, tx, number)
		if err != nil {
			return err
		}
		if appID != "" {
			if item.appID != appID {
				return ErrInstallationNotFound
			}
		} else if item.owner.orgID != "" {
			if _, err := ownedOrganization(ctx, tx, item.owner.login, actor.ID); err != nil {
				return err
			}
		} else if item.owner.userID != actor.ID {
			return ErrInstallationNotFound
		}
		result = item.Installation
		detail := map[string]any{"app_id": item.appID}
		var action string
		switch change {
		case InstallationSelectRepos:
			repos, repoNames, err := repositoriesForInstallation(ctx, tx, item.owner, names)
			if err != nil {
				return err
			}
			if err := setInstallationRepositories(ctx, tx, item.id, repos); err != nil {
				return err
			}
			result.RepositoryNames = repoNames
			action, detail["repository_ids"] = audit.ActionAppInstallationReposChanged, repos
		case InstallationSuspend:
			if item.SuspendedAt != nil && (appID != "" || !item.suspendedByApp) {
				return nil
			}
			var at time.Time
			err := tx.QueryRowContext(ctx, `
				UPDATE app_installations SET suspended_at = NOW(), suspended_by_app = $2
				WHERE id = $1 RETURNING suspended_at`, item.id, appID != "").Scan(&at)
			if err != nil {
				return err
			}
			result.SuspendedAt, action = &at, audit.ActionAppSuspended
		case InstallationUnsuspend:
			if item.SuspendedAt == nil {
				return nil
			}
			if appID != "" && !item.suspendedByApp {
				return ErrAppForbidden
			}
			if _, err := tx.ExecContext(ctx, "UPDATE app_installations SET suspended_at = NULL, suspended_by_app = FALSE WHERE id = $1", item.id); err != nil {
				return err
			}
			result.SuspendedAt, action = nil, audit.ActionAppUnsuspended
		case InstallationUninstall:
			if _, err := tx.ExecContext(ctx, "UPDATE app_installations SET uninstalled_at = NOW() WHERE id = $1", item.id); err != nil {
				return err
			}
			action = audit.ActionAppUninstalled
		}
		if _, err := tx.ExecContext(ctx, "UPDATE installation_tokens SET revoked_at = NOW() WHERE installation_id = $1 AND revoked_at IS NULL", item.id); err != nil {
			return err
		}
		event := ownerCredentialEvent(actor, item.owner, request, action, "installation", item.id, detail)
		if appID != "" {
			event.ActorKind, event.ActorID = audit.ActorGitHubApp, ""
		}
		if err := audit.Record(ctx, tx, event); err != nil {
			return err
		}
		if change == InstallationSelectRepos {
			return webhookevent.Enqueue(ctx, tx, webhookevent.Occurrence{Name: webhookevent.EventInstallationRepositories,
				Action: "added", Key: item.id + ":repositories", InstallationID: item.id, SenderID: actor.ID, SenderAppID: item.appID},
				webhookevent.InstallationRepositoriesPayload{Installation: webhookevent.Installation{ID: item.ID}})
		}
		hookAction := map[InstallationChange]string{InstallationSuspend: "suspend", InstallationUnsuspend: "unsuspend", InstallationUninstall: "deleted"}[change]
		if hookAction == "" {
			return nil
		}
		return webhookevent.Enqueue(ctx, tx, webhookevent.Occurrence{Name: webhookevent.EventInstallation,
			Action: hookAction, Key: item.id + ":" + string(change), InstallationID: item.id, SenderID: actor.ID, SenderAppID: item.appID},
			webhookevent.InstallationPayload{Installation: webhookevent.Installation{ID: item.ID}})
	})
	return result, err
}

func installationRepositories(ids []string) []webhookevent.InstalledRepository {
	items := make([]webhookevent.InstalledRepository, 0, len(ids))
	for _, id := range ids {
		items = append(items, webhookevent.InstalledRepository{ID: id})
	}
	return items
}

func repositoriesForInstallation(ctx context.Context, tx *sql.Tx, owner credentialOwner, names []string) ([]string, []string, error) {
	folded := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.ToLower(name)
		if !slices.Contains(folded, name) {
			folded = append(folded, name)
		}
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, name FROM repositories
		WHERE name_folded = ANY($3::text[]) AND (
		    organization_id = NULLIF($2, '')::uuid OR (organization_id IS NULL AND owner_id = NULLIF($1, '')::uuid)
		) ORDER BY name_folded FOR SHARE`, owner.userID, owner.orgID, folded)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	ids, canonical := make([]string, 0, len(folded)), make([]string, 0, len(folded))
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, nil, err
		}
		ids, canonical = append(ids, id), append(canonical, name)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(ids) != len(folded) {
		return nil, nil, ErrInstallationRepository
	}
	return ids, canonical, nil
}

func setInstallationRepositories(ctx context.Context, tx *sql.Tx, id string, repos []string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM app_installation_repositories WHERE installation_id = $1", id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO app_installation_repositories (installation_id, repository_id)
		SELECT $1, repo_id::uuid FROM unnest($2::text[]) AS selection(repo_id)`, id, repos)
	return err
}

func lockInstallation(ctx context.Context, tx *sql.Tx, number int64) (installRecord, error) {
	return scanInstallation(tx.QueryRowContext(ctx, installationProjection+" AND i.installation_number = $1 FOR UPDATE OF i", number))
}

func (s *PostgresStore) MintInstallationToken(ctx context.Context, appID string, number int64, selected []string, digest []byte, now, expires time.Time, request audit.RequestContext) (map[string]string, error) {
	var permissions map[string]string
	err := s.credentialTransaction(ctx, func(tx *sql.Tx) error {
		item, err := lockInstallation(ctx, tx, number)
		if err != nil {
			return err
		}
		if item.appID != appID {
			return ErrInstallationNotFound
		}
		if item.SuspendedAt != nil {
			return ErrInstallationSuspended
		}
		var repos string
		var rawPermissions []byte
		err = tx.QueryRowContext(ctx, `
			SELECT COALESCE(string_agg(r.id::text, ',' ORDER BY r.id), '') AS repository_ids,
			       a.permissions
			FROM apps a
			LEFT JOIN app_installation_repositories ir ON ir.installation_id = $1
			LEFT JOIN repositories r ON r.id = ir.repository_id AND (
			    r.organization_id = NULLIF($3, '')::uuid OR
			    (r.organization_id IS NULL AND r.owner_id = NULLIF($2, '')::uuid))
			WHERE a.id = $4
			GROUP BY a.permissions`, item.id, item.owner.userID, item.owner.orgID, appID).
			Scan(&repos, &rawPermissions)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(rawPermissions, &permissions); err != nil {
			return err
		}
		allowed := splitScopes(repos)
		if selected != nil {
			for _, id := range selected {
				if !slices.Contains(allowed, id) {
					return ErrInstallationRepository
				}
			}
			allowed = selected
		}
		if allowed == nil {
			allowed = []string{}
		}
		tokenID := newID()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO installation_tokens (id, installation_id, token_hash, repository_ids, created_at, expires_at)
			VALUES ($1, $2, $3, $4::text[]::uuid[], $5, $6)`, tokenID, item.id, digest, allowed, now, expires); err != nil {
			return err
		}
		event := ownerCredentialEvent(User{}, item.owner, request, audit.ActionAppTokenIssued, "installation_token", tokenID,
			map[string]any{"app_id": appID, "installation_id": item.id, "repository_ids": allowed, "permissions": permissions})
		event.ActorKind = audit.ActorGitHubApp
		return audit.Record(ctx, tx, event)
	})
	return permissions, err
}

func (s *PostgresStore) ResolveInstallationToken(ctx context.Context, digest []byte, now time.Time) (InstallationCredential, error) {
	var viewer InstallationCredential
	var expires time.Time
	var suspended, revoked sql.NullTime
	var permissions []byte
	var repos string
	err := s.db.QueryRowContext(ctx, `
		SELECT i.installation_number, a.id, a.slug, i.suspended_at, t.revoked_at, t.expires_at, a.permissions,
		       COALESCE(i.target_user_id::text, '') AS target_user_id,
		       COALESCE(i.target_org_id::text, '') AS target_org_id,
		       COALESCE(target.username, org.login) AS target_login,
		       COALESCE((
		           SELECT string_agg(r.id::text, ',' ORDER BY r.id)
		           FROM app_installation_repositories ir JOIN repositories r ON r.id = ir.repository_id
		           WHERE ir.installation_id = i.id AND r.id = ANY(t.repository_ids)
		             AND (r.organization_id = i.target_org_id OR
		                 (r.organization_id IS NULL AND r.owner_id = i.target_user_id))
		       ), '') AS repository_ids
		FROM installation_tokens t
		JOIN app_installations i ON i.id = t.installation_id
		JOIN apps a ON a.id = i.app_id
		LEFT JOIN users target ON target.id = i.target_user_id
		LEFT JOIN organizations org ON org.id = i.target_org_id
		LEFT JOIN users owner ON owner.id = a.owner_user_id
		WHERE t.token_hash = $1 AND i.uninstalled_at IS NULL
		  AND (i.target_org_id IS NOT NULL OR target.status = 'active')
		  AND (a.owner_org_id IS NOT NULL OR owner.status = 'active')`, digest).
		Scan(&viewer.InstallationID, &viewer.AppID, &viewer.AppSlug, &suspended, &revoked, &expires, &permissions,
			&viewer.OwnerUserID, &viewer.OrganizationID, &viewer.OwnerLogin, &repos)
	if errors.Is(err, sql.ErrNoRows) {
		return InstallationCredential{}, ErrInvalidToken
	}
	if err != nil {
		return InstallationCredential{}, err
	}
	if suspended.Valid {
		return InstallationCredential{}, ErrInstallationSuspended
	}
	if revoked.Valid {
		return InstallationCredential{}, ErrInvalidToken
	}
	if !expires.After(now) {
		return InstallationCredential{}, ErrInstallationTokenExpired
	}
	if err := json.Unmarshal(permissions, &viewer.Permissions); err != nil {
		return InstallationCredential{}, err
	}
	viewer.RepositoryIDs = splitScopes(repos)
	return viewer, nil
}

func (s *PostgresStore) RevokeInstallationToken(ctx context.Context, digest []byte, now time.Time, request audit.RequestContext) error {
	return s.credentialTransaction(ctx, func(tx *sql.Tx) error {
		var tokenID, installationID, appID string
		var owner credentialOwner
		err := tx.QueryRowContext(ctx, `
			UPDATE installation_tokens t SET revoked_at = $2
			FROM app_installations i
			WHERE i.id = t.installation_id AND t.token_hash = $1 AND t.revoked_at IS NULL AND t.expires_at > $2
			  AND i.suspended_at IS NULL AND i.uninstalled_at IS NULL
			RETURNING t.id, i.id, i.app_id, COALESCE(i.target_user_id::text, '') AS target_user_id,
			          COALESCE(i.target_org_id::text, '') AS target_org_id`, digest, now).
			Scan(&tokenID, &installationID, &appID, &owner.userID, &owner.orgID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidToken
		}
		if err != nil {
			return err
		}
		event := ownerCredentialEvent(User{}, owner, request, audit.ActionAppInstallationTokenRevoked, "installation_token", tokenID,
			map[string]any{"app_id": appID, "installation_id": installationID})
		event.ActorKind = audit.ActorInstallation
		return audit.Record(ctx, tx, event)
	})
}

func ownerCredentialEvent(actor User, owner credentialOwner, request audit.RequestContext, action, subjectType, subjectID string, detail map[string]any) audit.Event {
	event := accountCredentialEvent(actor, request, action, subjectType, subjectID, detail)
	if owner.orgID != "" {
		event.ScopeType, event.ScopeID = audit.ScopeOrganization, owner.orgID
	} else {
		event.ScopeID = owner.userID
	}
	return event
}
