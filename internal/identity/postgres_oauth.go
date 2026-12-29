package identity

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
)

type oauthTokenRecord struct {
	accessHash, refreshHash []byte
	expiresAt, refreshUntil time.Time
}

func newOAuthTokenPair(now time.Time) (OAuthTokenPair, oauthTokenRecord, error) {
	access, accessHash, err := newPrefixedToken(oauthAccessPrefix)
	if err != nil {
		return OAuthTokenPair{}, oauthTokenRecord{}, err
	}
	refresh, refreshHash, err := newPrefixedToken(oauthRefreshPrefix)
	if err != nil {
		return OAuthTokenPair{}, oauthTokenRecord{}, err
	}
	expires := now.Add(OAuthAccessLifetime)
	return OAuthTokenPair{AccessToken: access, RefreshToken: refresh, ExpiresAt: expires},
		oauthTokenRecord{accessHash: accessHash, refreshHash: refreshHash,
			expiresAt: expires, refreshUntil: now.Add(OAuthRefreshLifetime)}, nil
}

func (s *PostgresStore) RegisterOAuthApp(ctx context.Context, actor User, app OAuthApp, digest []byte, request audit.RequestContext) (OAuthApp, error) {
	id := newID()
	err := s.credentialTransaction(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			INSERT INTO oauth_apps (id, owner_id, client_id, client_secret_hash, name, homepage_url, callback_urls, requested_scopes)
			SELECT $1, id, $3, $4, $5, $6, $7, $8 FROM users WHERE id = $2 AND status = 'active'
			RETURNING created_at`,
			id, actor.ID, app.ClientID, digest, app.Name, app.HomepageURL, app.CallbackURLs, app.RequestedScopes).Scan(&app.CreatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInteractiveRequired
		}
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, accountCredentialEvent(actor, request, audit.ActionOAuthAppCreated, "oauth_app", id,
			map[string]any{"scopes": app.RequestedScopes, "public_client": app.Public}))
	})
	return app, err
}

func (s *PostgresStore) FindOAuthApp(ctx context.Context, clientID string) (OAuthApp, string, []byte, error) {
	if !hasTokenShape(clientID, "gn_oauth_") {
		return OAuthApp{}, "", nil, ErrOAuthAppNotFound
	}
	var app OAuthApp
	var id, callbacks, scopes string
	var digest []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT a.id, a.client_id, a.name, a.homepage_url, a.created_at, a.client_secret_hash,
		       array_to_string(a.callback_urls, chr(10)) AS callbacks,
		       array_to_string(a.requested_scopes, ',') AS scopes
		FROM oauth_apps a JOIN users u ON u.id = a.owner_id
		WHERE a.client_id = $1 AND u.status = 'active'`, clientID).
		Scan(&id, &app.ClientID, &app.Name, &app.HomepageURL, &app.CreatedAt, &digest, &callbacks, &scopes)
	if errors.Is(err, sql.ErrNoRows) {
		return OAuthApp{}, "", nil, ErrOAuthAppNotFound
	}
	if err != nil {
		return OAuthApp{}, "", nil, err
	}
	app.CallbackURLs = strings.Split(callbacks, "\n")
	app.RequestedScopes = splitScopes(scopes)
	app.Public = len(digest) == 0
	return app, id, digest, nil
}

func (s *PostgresStore) RecordOAuthConsent(ctx context.Context, actor User, appID string, input OAuthAuthorizeRequest, scopes []string, codeHash []byte, expiresAt time.Time, request audit.RequestContext) error {
	return s.credentialTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := activeUserOwner(ctx, tx, actor.ID); err != nil {
			return err
		}
		if err := lockOAuthApp(ctx, tx, appID); err != nil {
			return err
		}
		var authorizationID string
		if codeHash != nil {
			// Re-consent replaces the previous grant and its pending codes, tokens,
			// and scopes together. A refresh can never restore a superseded grant.
			if _, err := tx.ExecContext(ctx, `
				UPDATE oauth_authorizations SET revoked_at = NOW()
				WHERE app_id = $1 AND user_id = $2 AND revoked_at IS NULL`, appID, actor.ID); err != nil {
				return err
			}
			authorizationID = newID()
			var id string
			err := tx.QueryRowContext(ctx, `
				INSERT INTO oauth_authorizations (id, app_id, user_id, scopes)
				SELECT $1, $2, id, $4 FROM users WHERE id = $3 AND status = 'active'
				RETURNING id`, authorizationID, appID, actor.ID, scopes).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrInteractiveRequired
			}
			if err != nil {
				return err
			}
		}
		var claimed bool
		err := tx.QueryRowContext(ctx, `
			INSERT INTO oauth_authorization_codes
				(app_id, state_hash, authorization_id, code_hash, redirect_uri, code_challenge, expires_at)
			VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5, NULLIF($6, ''), $7)
			ON CONFLICT (app_id, state_hash) DO NOTHING
			RETURNING TRUE AS claimed`,
			appID, HashToken(input.State), authorizationID, codeHash, input.RedirectURI, input.Challenge, expiresAt).Scan(&claimed)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOAuthStateAlreadyUsed
		}
		if err != nil || authorizationID == "" {
			return err
		}
		return audit.Record(ctx, tx, accountCredentialEvent(actor, request, audit.ActionOAuthAppAuthorized, "oauth_authorization", authorizationID,
			map[string]any{"app_id": appID, "scopes": scopes}))
	})
}

func (s *PostgresStore) ExchangeOAuthCode(ctx context.Context, appID string, input OAuthCodeExchange, now time.Time, token oauthTokenRecord, request audit.RequestContext) ([]string, error) {
	var scopes string
	err := s.credentialTransaction(ctx, func(tx *sql.Tx) error {
		if err := lockOAuthApp(ctx, tx, appID); err != nil {
			return err
		}
		var authorizationID, userID, redirect, challenge string
		err := tx.QueryRowContext(ctx, `
			SELECT a.id, a.user_id, c.redirect_uri, COALESCE(c.code_challenge, '') AS challenge,
			       array_to_string(a.scopes, ',') AS scopes
			FROM oauth_authorization_codes c
			JOIN oauth_authorizations a ON a.id = c.authorization_id
			JOIN users u ON u.id = a.user_id
			WHERE c.code_hash = $1 AND c.app_id = $2 AND c.expires_at > $3 AND c.used_at IS NULL
			  AND a.revoked_at IS NULL AND u.status = 'active' AND u.machine_organization_id IS NULL`,
			HashToken(input.Code), appID, now).Scan(&authorizationID, &userID, &redirect, &challenge, &scopes)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOAuthInvalidGrant
		}
		if err != nil {
			return err
		}
		if redirect != input.RedirectURI {
			return ErrOAuthInvalidRedirect
		}
		if err := validateOAuthVerifier(challenge, input.Verifier); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE oauth_authorization_codes SET used_at = $2 WHERE code_hash = $1",
			HashToken(input.Code), now); err != nil {
			return err
		}
		id := newID()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO oauth_tokens (id, authorization_id, access_token_hash, refresh_token_hash, expires_at, refresh_expires_at)
			VALUES ($1, $2, $3, $4, $5, $6)`, id, authorizationID, token.accessHash,
			token.refreshHash, token.expiresAt, token.refreshUntil); err != nil {
			return err
		}
		return audit.Record(ctx, tx, oauthTokenEvent(audit.ActionOAuthTokenIssued, appID, userID, id, request))
	})
	return splitScopes(scopes), err
}

func (s *PostgresStore) RefreshOAuthToken(ctx context.Context, appID string, refreshHash []byte, now time.Time, token oauthTokenRecord, request audit.RequestContext) ([]string, error) {
	var scopes string
	err := s.credentialTransaction(ctx, func(tx *sql.Tx) error {
		if err := lockOAuthApp(ctx, tx, appID); err != nil {
			return err
		}
		var id, userID string
		err := tx.QueryRowContext(ctx, `
			UPDATE oauth_tokens t
			SET access_token_hash = $4, refresh_token_hash = $5, expires_at = $6, refresh_expires_at = $7
			FROM oauth_authorizations a JOIN users u ON u.id = a.user_id
			WHERE t.authorization_id = a.id AND a.app_id = $1 AND t.refresh_token_hash = $2
			  AND t.refresh_expires_at > $3 AND t.revoked_at IS NULL AND a.revoked_at IS NULL AND u.status = 'active'
			  AND u.machine_organization_id IS NULL
			RETURNING t.id, a.user_id, array_to_string(a.scopes, ',') AS scopes`,
			appID, refreshHash, now, token.accessHash, token.refreshHash, token.expiresAt, token.refreshUntil).
			Scan(&id, &userID, &scopes)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOAuthInvalidGrant
		}
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, oauthTokenEvent(audit.ActionOAuthTokenRefreshed, appID, userID, id, request))
	})
	return splitScopes(scopes), err
}

func (s *PostgresStore) RevokeOAuthToken(ctx context.Context, appID string, digest []byte, request audit.RequestContext) error {
	return s.credentialTransaction(ctx, func(tx *sql.Tx) error {
		if err := lockOAuthApp(ctx, tx, appID); err != nil {
			return err
		}
		var id, userID string
		err := tx.QueryRowContext(ctx, `
			UPDATE oauth_tokens t SET revoked_at = NOW() FROM oauth_authorizations a
			WHERE t.authorization_id = a.id AND a.app_id = $1 AND t.revoked_at IS NULL
			  AND (t.access_token_hash = $2 OR t.refresh_token_hash = $2)
			RETURNING t.id, a.user_id`, appID, digest).Scan(&id, &userID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, oauthTokenEvent(audit.ActionOAuthTokenRevoked, appID, userID, id, request))
	})
}

func (s *PostgresStore) ResolveOAuthToken(ctx context.Context, hash []byte, now time.Time) (User, error) {
	var user User
	var scopes string
	var expires time.Time
	err := s.db.QueryRowContext(ctx, `
		SELECT u.id, u.username, u.email, u.status, u.is_admin, u.created_at,
		       array_to_string(a.scopes, ',') AS scopes, t.expires_at
		FROM oauth_tokens t
		JOIN oauth_authorizations a ON a.id = t.authorization_id
		JOIN oauth_apps p ON p.id = a.app_id
		JOIN users u ON u.id = a.user_id
		JOIN users owner ON owner.id = p.owner_id
		WHERE t.access_token_hash = $1 AND t.revoked_at IS NULL
		  AND a.revoked_at IS NULL AND u.status = 'active' AND owner.status = 'active'
		  AND u.machine_organization_id IS NULL`, hash).
		Scan(&user.ID, &user.Username, &user.Email, &user.Status, &user.IsAdmin, &user.CreatedAt, &scopes, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrInvalidToken
	}
	if err != nil {
		return User{}, err
	}
	if !expires.After(now) {
		return User{}, ErrOAuthAccessExpired
	}
	user.TokenCredential = &TokenCredential{Kind: TokenKindOAuth, Scopes: splitScopes(scopes)}
	return user, nil
}

func (s *PostgresStore) ListOAuthAuthorizations(ctx context.Context, userID, organization, reviewerID string) ([]AuthorizedOAuthApp, error) {
	const projection = `
		SELECT app.client_id, app.name, app.homepage_url, u.username,
		       array_to_string(a.scopes, ',') AS scopes, a.created_at
		FROM oauth_authorizations a JOIN oauth_apps app ON app.id = a.app_id
		JOIN users u ON u.id = a.user_id
		JOIN users owner ON owner.id = app.owner_id
		WHERE a.revoked_at IS NULL AND u.status = 'active' AND owner.status = 'active'`
	const order = " ORDER BY a.created_at DESC, app.client_id, u.username"
	if organization == "" {
		rows, err := s.db.QueryContext(ctx, projection+" AND u.id = $1"+order, userID)
		return scanOAuthAuthorizations(rows, err)
	}
	orgID, err := s.organizationOwnerID(ctx, organization, reviewerID)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, projection+`
		AND a.scopes && ARRAY['repo', 'public_repo', 'read:org', 'write:org', 'admin:org',
		                       'packages', 'read:packages', 'write:packages']::text[]
		AND (u.is_admin OR EXISTS (
		        SELECT 1 FROM organization_members m WHERE m.organization_id = $1 AND m.user_id = u.id
		     ) OR EXISTS (
		        SELECT 1 FROM outside_collaborators o WHERE o.organization_id = $1 AND o.user_id = u.id
		     ) OR EXISTS (
		        SELECT 1 FROM repository_collaborators c JOIN repositories r ON r.id = c.repository_id
		        WHERE r.organization_id = $1 AND c.user_id = u.id
		     ))`+order, orgID)
	return scanOAuthAuthorizations(rows, err)
}

func scanOAuthAuthorizations(rows *sql.Rows, err error) ([]AuthorizedOAuthApp, error) {
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := []AuthorizedOAuthApp{}
	for rows.Next() {
		var app AuthorizedOAuthApp
		var scopes string
		if err := rows.Scan(&app.ClientID, &app.Name, &app.HomepageURL, &app.Username, &scopes, &app.AuthorizedAt); err != nil {
			return nil, err
		}
		app.Scopes = splitScopes(scopes)
		result = append(result, app)
	}
	return result, rows.Err()
}

func (s *PostgresStore) RevokeOAuthAuthorization(ctx context.Context, actor User, clientID string, request audit.RequestContext) error {
	_, appID, _, err := s.FindOAuthApp(ctx, clientID)
	if err != nil {
		return err
	}
	return s.credentialTransaction(ctx, func(tx *sql.Tx) error {
		if err := lockOAuthApp(ctx, tx, appID); err != nil {
			return err
		}
		var authorizationID string
		err := tx.QueryRowContext(ctx, `
			UPDATE oauth_authorizations SET revoked_at = NOW()
			WHERE app_id = $1 AND user_id = $2 AND revoked_at IS NULL
			RETURNING id`, appID, actor.ID).Scan(&authorizationID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOAuthAppNotFound
		}
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, accountCredentialEvent(actor, request, audit.ActionOAuthAuthorizationRevoked,
			"oauth_authorization", authorizationID, map[string]any{"app_id": appID}))
	})
}

// Credential changes lock the registration in a consistent order. State claims,
// grant replacement, code consumption, refresh, and revocation are serialized.
func lockOAuthApp(ctx context.Context, tx *sql.Tx, appID string) error {
	var id string
	err := tx.QueryRowContext(ctx, "SELECT id FROM oauth_apps WHERE id = $1 FOR UPDATE", appID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrOAuthAppNotFound
	}
	return err
}

func (s *PostgresStore) credentialTransaction(ctx context.Context, run func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func accountCredentialEvent(actor User, request audit.RequestContext, action, subjectType, subjectID string, detail map[string]any) audit.Event {
	id, kind, source, agent := audit.Actor(actor.ID, actor.IsAdmin, request)
	return audit.Event{Action: action, ActorID: id, ActorKind: kind, ScopeType: audit.ScopeAccount, ScopeID: id,
		SubjectType: subjectType, SubjectID: subjectID, Detail: detail, SourceAddress: source, UserAgent: agent}
}

func oauthTokenEvent(action, appID, userID, tokenID string, request audit.RequestContext) audit.Event {
	return audit.Event{Action: action, ActorKind: audit.ActorOAuthApp, ScopeType: audit.ScopeAccount, ScopeID: userID,
		SubjectType: "oauth_token", SubjectID: tokenID, Detail: map[string]any{"app_id": appID},
		SourceAddress: request.SourceAddress, UserAgent: request.UserAgent}
}
