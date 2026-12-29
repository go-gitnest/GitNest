package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
)

// splitScopes reads the delimited scope set a query produced.
//
// A write passes a plain `[]string`, which the driver encodes as a `TEXT[]` correctly; only
// the read side needed a representation, and the query supplies a delimited string so no
// array literal is parsed here.
func splitScopes(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, scopeSeparator)
}

// The PostgreSQL implementation of personal access tokens.
//
// Two rules from the documents shape every statement here, and they are the reason the
// queries look the way they do:
//
//   - **Only the digest is compared, and a revoked token is not returned.** The
//     lookup checks `revoked_at` before the credential reaches the service, so a
//     revoked token cannot authenticate another request.
//   - **Revocation is a timestamp, never a delete.** The audit record has to name a token
//     that still exists, and a listing has to show what was revoked and when.

// scopeSeparator delimits the scope set in a read.
//
// A scope is a short lowercase identifier from a fixed set, so it cannot contain this
// character; the choice is therefore safe rather than merely convenient, and it is stated
// because a delimiter that a value could contain would split one scope into two.
const scopeSeparator = ","

// tokenColumns is the projection every read shares, so a scan can never drift from the
// query that feeds it.
//
// **The scope array is read as a delimited string, and the database does the
// serialisation.** The alternative was to scan a `TEXT[]` in Go, and that path is a dead
// end with this driver: the pgx stdlib returns an array column as a `string` and fills
// neither `*[]string` nor `*pgtype.Array[string]`, so Go would have to parse a PostgreSQL
// array literal — a small parser to get wrong about quoting, escaping, and NULLs, for a
// column whose contents this package controls. `array_to_string` produces a value the
// scan can read directly, and the delimiter is a character no scope contains.
const tokenColumns = `id AS token_id, user_id AS token_user_id, name AS token_name,
	token_prefix AS token_prefix, kind AS token_kind,
	array_to_string(scopes, '` + scopeSeparator + `') AS token_scopes,
	selector AS token_selector, selector_owner_id AS token_selector_owner_id,
	created_at AS token_created_at, expires_at AS token_expires_at,
	last_used_at AS token_last_used_at, revoked_at AS token_revoked_at`

// CreateToken stores a new token.
//
// The prefix and the digest are written in one statement, so a row can never exist with
// one and not the other.
func (s *PostgresStore) CreateToken(ctx context.Context, token NewTokenRecord) (Token, error) {
	if token.Kind == "" {
		token.Kind = TokenKindClassic
	}
	if token.Kind == TokenKindClassic && len(token.Scopes) == 0 {
		token.Scopes = []string{ScopeRepo}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Token{}, fmt.Errorf("begin the token creation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if token.MachineOrganizationID != "" {
		var found string
		err := tx.QueryRowContext(ctx, `SELECT id AS machine_user_id FROM users
			WHERE id = $1 AND status = 'active' AND machine_organization_id = $2 FOR SHARE`, token.UserID, token.MachineOrganizationID).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return Token{}, ErrInvalidCredentials
		}
		if err != nil {
			return Token{}, err
		}
	}

	// Owner selectors are polymorphic. A deleted owner can no longer match a
	// resource, and creation must still reject a nonexistent owner.
	if err := validateTokenOwner(ctx, tx, token.SelectorOwnerID); err != nil {
		return Token{}, err
	}
	for _, grant := range token.Permissions {
		if grant.OwnerID != token.SelectorOwnerID {
			if err := validateTokenOwner(ctx, tx, grant.OwnerID); err != nil {
				return Token{}, err
			}
		}
	}

	var created Token
	var scopes string
	var kind string
	var selector, selectorOwner sql.NullString
	var expires, lastUsed, revoked sql.NullTime

	err = tx.QueryRowContext(ctx, `
		INSERT INTO personal_access_tokens
			(id, user_id, name, token_prefix, token_hash, kind, scopes, selector, selector_owner_id, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), NULLIF($9, '')::uuid, $10)
		RETURNING `+tokenColumns,
		token.ID, token.UserID, token.Name, token.TokenPrefix, token.TokenHash,
		token.Kind, token.Scopes, token.Selector, token.SelectorOwnerID, token.ExpiresAt,
	).Scan(&created.ID, &created.UserID, &created.Name, &created.Prefix, &kind, &scopes,
		&selector, &selectorOwner, &created.CreatedAt, &expires, &lastUsed, &revoked)
	if err != nil {
		return Token{}, fmt.Errorf("create the token: %w", err)
	}
	created.Kind = TokenKind(kind)
	created.Scopes = splitScopes(scopes)
	created.Selector = FineGrainedSelector(selector.String)
	created.SelectorOwnerID = selectorOwner.String
	created.ExpiresAt = timeOrNil(expires)
	created.LastUsedAt = timeOrNil(lastUsed)
	created.RevokedAt = timeOrNil(revoked)
	created.Permissions = append([]FineGrainedPermission(nil), token.Permissions...)
	if len(token.Permissions) > 0 {
		for _, permission := range token.Permissions {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO fine_grained_token_permissions
					(token_id, resource, level, repository_id, owner_id)
				VALUES ($1, $2, $3, NULLIF($4, '')::uuid, NULLIF($5, '')::uuid)`,
				token.ID, permission.Resource, permission.Level, permission.RepositoryID, permission.OwnerID); err != nil {
				return Token{}, fmt.Errorf("create token permissions: %w", err)
			}
		}
	}
	if token.Audit != nil {
		event := *token.Audit
		event.SubjectID = token.ID
		if err := audit.Record(ctx, tx, event); err != nil {
			return Token{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Token{}, fmt.Errorf("commit the token creation: %w", err)
	}
	return created, nil
}

func validateTokenOwner(ctx context.Context, tx *sql.Tx, id string) error {
	if id == "" {
		return nil
	}
	var found bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)
		    OR EXISTS (SELECT 1 FROM organizations WHERE id = $1) AS owner_exists`, id).Scan(&found)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: the selected owner does not exist", ErrInvalidTokenRequest)
	}
	return nil
}

// FindTokenByHash resolves a presented token to its account.
//
// One statement joins the token to its account, so a token whose account has been
// deleted finds nothing rather than resolving to a missing row — the foreign key makes
// that impossible today, and the join keeps it impossible if the delete rule changes.
//
// A revoked token is excluded by the predicate rather than by a check afterwards, which
// is what makes revocation take effect on the next request
// (`docs/architecture/secrets.md`: "a revoked session, token, or key fails on the next
// request, and any cache that could answer otherwise is invalidated on revocation").
// Nothing caches this, so the predicate is the whole of it.
func (s *PostgresStore) FindTokenByHash(ctx context.Context, tokenHash []byte) (User, Token, error) {
	var user User
	var token Token
	var scopes string
	var kind string
	var selector, selectorOwner sql.NullString
	var expires, lastUsed, revoked sql.NullTime

	err := s.db.QueryRowContext(ctx, `
		SELECT u.id AS user_id, u.username AS user_username, u.email AS user_email,
		       u.status AS user_status, u.is_admin AS user_is_admin, u.created_at AS user_created_at,
		       COALESCE(u.machine_organization_id::text, '') AS machine_organization_id,
		       t.id AS token_id, t.user_id AS token_user_id, t.name AS token_name,
		       t.token_prefix AS token_prefix, t.kind AS token_kind,
		       array_to_string(t.scopes, '`+scopeSeparator+`') AS token_scopes,
		       t.selector AS token_selector, t.selector_owner_id AS token_selector_owner_id,
		       t.created_at AS token_created_at, t.expires_at AS token_expires_at,
		       t.last_used_at AS token_last_used_at, t.revoked_at AS token_revoked_at
		FROM personal_access_tokens t
		JOIN users u ON u.id = t.user_id
		WHERE t.token_hash = $1`, tokenHash,
	).Scan(&user.ID, &user.Username, &user.Email, &user.Status, &user.IsAdmin, &user.CreatedAt, &user.MachineOrganizationID,
		&token.ID, &token.UserID, &token.Name, &token.Prefix, &kind, &scopes,
		&selector, &selectorOwner, &token.CreatedAt, &expires, &lastUsed, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, Token{}, ErrInvalidToken
	}
	if err != nil {
		return User{}, Token{}, fmt.Errorf("resolve the token: %w", err)
	}
	if revoked.Valid {
		return User{}, Token{}, ErrInvalidToken
	}
	if expires.Valid && !expires.Time.After(time.Now()) {
		return User{}, Token{}, ErrExpiredToken
	}

	// A disabled account's token stops working, which is the rule administration.md
	// states for every credential: "Disable is preferred over delete", and an enable that
	// "does not restore revoked sessions, tokens, or keys" is only true if a disabled
	// account is refused here rather than at the session layer.
	if user.Status != StatusActive {
		return User{}, Token{}, ErrAccountDisabled
	}

	token.Kind = TokenKind(kind)
	token.Scopes = splitScopes(scopes)
	token.Selector = FineGrainedSelector(selector.String)
	token.SelectorOwnerID = selectorOwner.String
	token.ExpiresAt = timeOrNil(expires)
	token.LastUsedAt = timeOrNil(lastUsed)
	token.RevokedAt = timeOrNil(revoked)
	if err := s.markTokenUsed(ctx, token.ID); err != nil {
		return User{}, Token{}, err
	}
	tokenNow := time.Now().UTC()
	token.LastUsedAt = &tokenNow
	permissions, err := s.listFineGrainedPermissions(ctx, token.ID)
	if err != nil {
		return User{}, Token{}, err
	}
	token.Permissions = permissions
	return user, token, nil
}

// ListTokens returns an account's tokens, newest first.
//
// Revoked tokens are included, because the listing is where an owner sees what was
// revoked and when — and because omitting them would make a token appear to have
// vanished rather than to have been revoked.
func (s *PostgresStore) ListTokens(ctx context.Context, userID string) ([]Token, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+tokenColumns+`
		FROM personal_access_tokens
		WHERE user_id = $1
		ORDER BY created_at DESC, id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list the tokens: %w", err)
	}

	tokens := []Token{}
	for rows.Next() {
		var token Token
		var scopes string
		var kind string
		var selector, selectorOwner sql.NullString
		var expires, lastUsed, revoked sql.NullTime
		if err := rows.Scan(&token.ID, &token.UserID, &token.Name, &token.Prefix, &kind, &scopes,
			&selector, &selectorOwner, &token.CreatedAt, &expires, &lastUsed, &revoked); err != nil {
			return nil, fmt.Errorf("read a token: %w", err)
		}
		token.Kind = TokenKind(kind)
		token.Selector = FineGrainedSelector(selector.String)
		token.SelectorOwnerID = selectorOwner.String
		token.ExpiresAt = timeOrNil(expires)
		token.Scopes = splitScopes(scopes)
		token.LastUsedAt = timeOrNil(lastUsed)
		token.RevokedAt = timeOrNil(revoked)
		tokens = append(tokens, token)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("list the tokens: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the tokens: %w", err)
	}
	for index := range tokens {
		permissions, err := s.listFineGrainedPermissions(ctx, tokens[index].ID)
		if err != nil {
			return nil, err
		}
		tokens[index].Permissions = permissions
	}
	return tokens, nil
}

// RevokeToken stops one token working.
//
// The update is scoped to the owning account, so a caller cannot revoke a token it does
// not own even if it learns the identifier — the authorization is in the statement rather
// than in a check before it, which is what makes the two impossible to separate.
//
// It reports whether a live token was revoked. Revoking an already-revoked token is not
// an error and reports false, so a retry is safe and a caller can tell the two apart.
func (s *PostgresStore) RevokeToken(ctx context.Context, userID, tokenID string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
		UPDATE personal_access_tokens SET revoked_at = NOW()
		WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`, tokenID, userID)
	if err != nil {
		return false, fmt.Errorf("revoke the token: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("revoke the token: %w", err)
	}
	return affected > 0, nil
}

// RevokeTokenByPrefix revokes every live token whose display prefix matches.
//
// It returns the count rather than a boolean, and that is deliberate:
// `administration.md` gives the operator a command that names a token "by its display
// prefix", and a prefix is short enough that two tokens can share one. Reporting the
// count lets the caller refuse an ambiguous prefix instead of revoking a token the
// operator did not mean.
func (s *PostgresStore) RevokeTokenByPrefix(ctx context.Context, prefix string) (int, error) {
	result, err := s.db.ExecContext(ctx, `
		UPDATE personal_access_tokens SET revoked_at = NOW()
		WHERE token_prefix = $1 AND revoked_at IS NULL`, prefix)
	if err != nil {
		return 0, fmt.Errorf("revoke the token by prefix: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("revoke the token by prefix: %w", err)
	}
	return int(affected), nil
}

func (s *PostgresStore) markTokenUsed(ctx context.Context, tokenID string) error {
	if _, err := s.db.ExecContext(ctx, `
		UPDATE personal_access_tokens
		SET last_used_at = NOW()
		WHERE id = $1 AND revoked_at IS NULL
		  AND (expires_at IS NULL OR expires_at > NOW())`, tokenID); err != nil {
		return fmt.Errorf("record token use: %w", err)
	}
	return nil
}

func (s *PostgresStore) listFineGrainedPermissions(ctx context.Context, tokenID string) ([]FineGrainedPermission, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT resource AS permission_resource, level AS permission_level,
		       COALESCE(repository_id::text, '') AS permission_repository_id,
		       COALESCE(owner_id::text, '') AS permission_owner_id
		FROM fine_grained_token_permissions
		WHERE token_id = $1
		ORDER BY resource, level, repository_id, owner_id`, tokenID)
	if err != nil {
		return nil, fmt.Errorf("list token permissions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	permissions := []FineGrainedPermission{}
	for rows.Next() {
		var permission FineGrainedPermission
		if err := rows.Scan(&permission.Resource, &permission.Level, &permission.RepositoryID, &permission.OwnerID); err != nil {
			return nil, fmt.Errorf("read token permission: %w", err)
		}
		permissions = append(permissions, permission)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list token permissions: %w", err)
	}
	return permissions, nil
}

// timeOrNil converts a nullable timestamp to a pointer.
func timeOrNil(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	return &value.Time
}
