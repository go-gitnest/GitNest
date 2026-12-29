package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/go-gitnest/GitNest/internal/assignees"
	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/jackc/pgx/v5/pgconn"
)

// schemaCheckSQL reports whether the repository columns exist in the schema the
// connection is using.
//
// It checks a column rather than the migration ledger, because a ledger row
// written by hand would otherwise claim a schema that is not there.
const schemaCheckSQL = `
	SELECT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name = 'repositories'
		  AND column_name = 'storage_id'
	)`

// auditSchemaCheckSQL reports whether the ledger exists, which phase 1 needs
// because every change writes a record in the same transaction.
const auditSchemaCheckSQL = `
	SELECT to_regclass(current_schema() || '.audit_events') IS NOT NULL`

// repositoryColumns is the projection every repository read shares.
//
// The folded name is deliberately absent: it is a lookup key, never a value a
// caller needs, and leaving it out keeps the scan and the projection in step.

const repositoryColumns = `id, COALESCE(owner_id::text, ''), COALESCE(organization_id::text, ''), COALESCE(upstream_id::text, ''), name, description, visibility,
	COALESCE(default_branch, ''), storage_id, archived_at IS NOT NULL, is_template, created_at, updated_at`

// PostgresStore persists repositories in PostgreSQL.
type PostgresStore struct {
	db     *sql.DB
	access interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
}

// NewPostgresStore returns a store backed by an open pool.
func NewPostgresStore(db *sql.DB) *PostgresStore {
	return &PostgresStore{db: db, access: db}
}

// WithAccessTransaction binds the reads used by Service.Require to tx.
func (s *PostgresStore) WithAccessTransaction(tx *sql.Tx) *PostgresStore {
	return &PostgresStore{db: s.db, access: tx}
}

// Create inserts a repository and its creation record in one transaction.
func (s *PostgresStore) Create(ctx context.Context, newRepository New, event audit.Event) (Repository, error) {
	return s.change(ctx, event, "create the repository", func(tx *sql.Tx) (Repository, error) {
		found, err := scanRepository(tx.QueryRowContext(ctx, `
			INSERT INTO repositories (id, owner_id, organization_id, upstream_id, name, name_folded, description, visibility, storage_id, default_branch, is_template)
			VALUES ($1, NULLIF($2, '')::uuid, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, $5, $6, $7, $8, $9, NULLIF($10, ''), $11)
			RETURNING `+repositoryColumns,
			newRepository.ID, newRepository.OwnerID, newRepository.OrganizationID, newRepository.UpstreamID, newRepository.Name, newRepository.NameFolded,
			newRepository.Description, string(newRepository.Visibility), newRepository.StorageID, newRepository.DefaultBranch, newRepository.IsTemplate,
		))
		if err != nil {
			return Repository{}, mapRepositoryError(err, "create the repository")
		}
		return found, nil
	})
}

// FindByID returns one repository.
func (s *PostgresStore) FindByID(ctx context.Context, id string) (Repository, error) {
	if err := s.requireSchema(ctx); err != nil {
		return Repository{}, err
	}
	found, err := scanRepository(s.access.QueryRowContext(ctx,
		"SELECT "+repositoryColumns+" FROM repositories WHERE id = $1", id))
	if errors.Is(err, sql.ErrNoRows) {
		return Repository{}, ErrNotFound
	}
	if err != nil {
		return Repository{}, fmt.Errorf("find the repository: %w", err)
	}
	return found, nil
}

// FindByOwnerAndFoldedName resolves a repository from an owner and a folded name.
func (s *PostgresStore) FindByOwnerAndFoldedName(ctx context.Context, ownerID, nameFolded string) (Repository, error) {
	if err := s.requireSchema(ctx); err != nil {
		return Repository{}, err
	}
	found, err := scanRepository(s.db.QueryRowContext(ctx,
		"SELECT "+repositoryColumns+" FROM repositories WHERE owner_id = $1 AND name_folded = $2",
		ownerID, nameFolded))
	if errors.Is(err, sql.ErrNoRows) {
		return Repository{}, ErrNotFound
	}
	if err != nil {
		return Repository{}, fmt.Errorf("find the repository: %w", err)
	}
	return found, nil
}

// FindByOrganizationAndFoldedName resolves a repository in an organization namespace.
func (s *PostgresStore) FindByOrganizationAndFoldedName(ctx context.Context, organizationID, nameFolded string) (Repository, error) {
	if err := s.requireSchema(ctx); err != nil {
		return Repository{}, err
	}
	found, err := scanRepository(s.db.QueryRowContext(ctx,
		"SELECT "+repositoryColumns+" FROM repositories WHERE organization_id = $1 AND name_folded = $2",
		organizationID, nameFolded))
	if errors.Is(err, sql.ErrNoRows) {
		return Repository{}, ErrNotFound
	}
	if err != nil {
		return Repository{}, fmt.Errorf("find the organization repository: %w", err)
	}
	return found, nil
}

// RoleFor returns the direct grant a user holds on a repository.
func (s *PostgresStore) RoleFor(ctx context.Context, repoID, userID string) (Level, bool, error) {
	if err := s.requireSchema(ctx); err != nil {
		return LevelNone, false, err
	}
	var role string
	err := s.access.QueryRowContext(ctx,
		"SELECT role FROM repository_collaborators WHERE repository_id = $1 AND user_id = $2",
		repoID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return LevelNone, false, nil
	}
	if err != nil {
		return LevelNone, false, fmt.Errorf("read the collaborator grant: %w", err)
	}
	level, err := parseRole(role)
	if err != nil {
		return LevelNone, false, err
	}
	return level, true, nil
}

// Rename changes the name, leaving owner_id and storage_id untouched.
func (s *PostgresStore) Rename(ctx context.Context, repoID, name, nameFolded string, event audit.Event) (Repository, error) {
	return s.change(ctx, event, "rename the repository", func(tx *sql.Tx) (Repository, error) {
		found, err := scanRepository(tx.QueryRowContext(ctx, `
			UPDATE repositories
			SET name = $2, name_folded = $3, updated_at = NOW()
			WHERE id = $1
			RETURNING `+repositoryColumns, repoID, name, nameFolded))
		if errors.Is(err, sql.ErrNoRows) {
			return Repository{}, ErrNotFound
		}
		if err != nil {
			return Repository{}, mapRepositoryError(err, "rename the repository")
		}
		return found, nil
	})
}

// SetVisibility changes the visibility of a repository.
func (s *PostgresStore) SetVisibility(ctx context.Context, repoID string, visibility Visibility, event audit.Event) (Repository, error) {
	return s.change(ctx, event, "change the visibility", func(tx *sql.Tx) (Repository, error) {
		found, err := scanRepository(tx.QueryRowContext(ctx, `
			UPDATE repositories
			SET visibility = $2, updated_at = NOW()
			WHERE id = $1
			RETURNING `+repositoryColumns, repoID, string(visibility)))
		if errors.Is(err, sql.ErrNoRows) {
			return Repository{}, ErrNotFound
		}
		if err != nil {
			return Repository{}, fmt.Errorf("change the visibility: %w", err)
		}
		return found, nil
	})
}

// SetDefaultBranch changes the default branch of a repository.
func (s *PostgresStore) SetDefaultBranch(ctx context.Context, repoID, branch string, event audit.Event) (Repository, error) {
	return s.change(ctx, event, "change the default branch", func(tx *sql.Tx) (Repository, error) {
		found, err := scanRepository(tx.QueryRowContext(ctx, `
			UPDATE repositories
			SET default_branch = $2, updated_at = NOW()
			WHERE id = $1
			RETURNING `+repositoryColumns, repoID, branch))
		if errors.Is(err, sql.ErrNoRows) {
			return Repository{}, ErrNotFound
		}
		if err != nil {
			return Repository{}, fmt.Errorf("change the default branch: %w", err)
		}
		return found, nil
	})
}

// SetArchived sets or clears the archive flag.
func (s *PostgresStore) SetArchived(ctx context.Context, repoID string, archived bool, event audit.Event) (Repository, error) {
	return s.change(ctx, event, "change the archive state", func(tx *sql.Tx) (Repository, error) {
		found, err := scanRepository(tx.QueryRowContext(ctx, `
			UPDATE repositories
			SET archived_at = CASE WHEN $2 THEN NOW() ELSE NULL END, updated_at = NOW()
			WHERE id = $1
			RETURNING `+repositoryColumns, repoID, archived))
		if errors.Is(err, sql.ErrNoRows) {
			return Repository{}, ErrNotFound
		}
		if err != nil {
			return Repository{}, fmt.Errorf("change the archive state: %w", err)
		}
		return found, nil
	})
}

// SetTemplate changes the template flag and records the change.
func (s *PostgresStore) SetTemplate(ctx context.Context, repoID string, isTemplate bool, event audit.Event) (Repository, error) {
	return s.change(ctx, event, "change the repository template flag", func(tx *sql.Tx) (Repository, error) {
		found, err := scanRepository(tx.QueryRowContext(ctx, `
			UPDATE repositories SET is_template = $2, updated_at = NOW()
			WHERE id = $1 RETURNING `+repositoryColumns, repoID, isTemplate))
		if errors.Is(err, sql.ErrNoRows) {
			return Repository{}, ErrNotFound
		}
		if err != nil {
			return Repository{}, fmt.Errorf("change the repository template flag: %w", err)
		}
		return found, nil
	})
}

func (s *PostgresStore) TransferNameTaken(ctx context.Context, ownerID, organizationID, nameFolded, excludeRepoID string) (bool, error) {
	if err := s.requireSchema(ctx); err != nil {
		return false, err
	}
	var found bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM repositories
			WHERE id <> $4 AND name_folded = $3
			  AND ((NULLIF($1, '')::uuid IS NOT NULL AND owner_id = NULLIF($1, '')::uuid AND organization_id IS NULL)
			    OR (NULLIF($2, '')::uuid IS NOT NULL AND organization_id = NULLIF($2, '')::uuid))
		)`, ownerID, organizationID, nameFolded, excludeRepoID).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("check the transfer name: %w", err)
	}
	return found, nil
}

func (s *PostgresStore) CreateTransfer(ctx context.Context, n NewRepositoryTransfer, event audit.Event) (RepositoryTransfer, error) {
	if err := s.requireSchema(ctx); err != nil {
		return RepositoryTransfer{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RepositoryTransfer{}, fmt.Errorf("begin repository transfer: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var nameFolded, sourceOwner, sourceOrganization string
	if err := tx.QueryRowContext(ctx, `SELECT name_folded, COALESCE(owner_id::text,''), COALESCE(organization_id::text,'') FROM repositories WHERE id=$1 FOR UPDATE`, n.RepositoryID).Scan(&nameFolded, &sourceOwner, &sourceOrganization); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RepositoryTransfer{}, ErrNotFound
		}
		return RepositoryTransfer{}, fmt.Errorf("lock repository for transfer: %w", err)
	}
	if sourceOwner != n.SourceOwnerID || sourceOrganization != n.SourceOrganizationID {
		return RepositoryTransfer{}, ErrTransferNotPending
	}
	var taken bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM repositories
			WHERE id <> $4 AND name_folded = $3
			  AND ((NULLIF($1, '')::uuid IS NOT NULL AND owner_id = NULLIF($1, '')::uuid AND organization_id IS NULL)
			    OR (NULLIF($2, '')::uuid IS NOT NULL AND organization_id = NULLIF($2, '')::uuid))
		)`, n.TargetOwnerID, n.TargetOrganizationID, nameFolded, n.RepositoryID).Scan(&taken); err != nil {
		return RepositoryTransfer{}, fmt.Errorf("check transfer name: %w", err)
	}
	if taken {
		return RepositoryTransfer{}, ErrNameTaken
	}
	transfer, err := scanTransfer(tx.QueryRowContext(ctx, `
		INSERT INTO repository_transfers
		(id, repository_id, source_owner_id, source_organization_id, target_owner_id, target_organization_id, initiated_by)
		VALUES ($1,$2,NULLIF($3,'')::uuid,NULLIF($4,'')::uuid,NULLIF($5,'')::uuid,NULLIF($6,'')::uuid,$7)
		RETURNING id, repository_id, COALESCE(source_owner_id::text,''), COALESCE(source_organization_id::text,''),
		COALESCE(target_owner_id::text,''), COALESCE(target_organization_id::text,''), initiated_by, status, created_at, updated_at`,
		n.ID, n.RepositoryID, n.SourceOwnerID, n.SourceOrganizationID, n.TargetOwnerID, n.TargetOrganizationID, n.InitiatedBy))
	if err != nil {
		if strings.Contains(err.Error(), "repository_transfers_pending_repository_key") {
			return RepositoryTransfer{}, ErrTransferNotPending
		}
		return RepositoryTransfer{}, fmt.Errorf("create repository transfer: %w", err)
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return RepositoryTransfer{}, err
	}
	if err := tx.Commit(); err != nil {
		return RepositoryTransfer{}, fmt.Errorf("commit repository transfer: %w", err)
	}
	return transfer, nil
}

func (s *PostgresStore) FindTransfer(ctx context.Context, id string) (RepositoryTransfer, error) {
	if err := s.requireSchema(ctx); err != nil {
		return RepositoryTransfer{}, err
	}
	transfer, err := scanTransfer(s.db.QueryRowContext(ctx, `
		SELECT id, repository_id, COALESCE(source_owner_id::text,''), COALESCE(source_organization_id::text,''),
		COALESCE(target_owner_id::text,''), COALESCE(target_organization_id::text,''), initiated_by, status, created_at, updated_at
		FROM repository_transfers WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return RepositoryTransfer{}, ErrTransferNotFound
	}
	if err != nil {
		return RepositoryTransfer{}, fmt.Errorf("find repository transfer: %w", err)
	}
	return transfer, nil
}

func (s *PostgresStore) AcceptTransfer(ctx context.Context, id string, event audit.Event) (Repository, error) {
	if err := s.requireSchema(ctx); err != nil {
		return Repository{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Repository{}, fmt.Errorf("begin transfer acceptance: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	transfer, err := scanTransfer(tx.QueryRowContext(ctx, `
		SELECT id, repository_id, COALESCE(source_owner_id::text,''), COALESCE(source_organization_id::text,''),
		COALESCE(target_owner_id::text,''), COALESCE(target_organization_id::text,''), initiated_by, status, created_at, updated_at
		FROM repository_transfers WHERE id=$1 FOR UPDATE`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Repository{}, ErrTransferNotFound
	}
	if err != nil {
		return Repository{}, fmt.Errorf("lock repository transfer: %w", err)
	}
	if transfer.Status != TransferPending {
		return Repository{}, ErrTransferNotPending
	}
	var nameFolded string
	if err := tx.QueryRowContext(ctx, `SELECT name_folded FROM repositories WHERE id=$1 FOR UPDATE`, transfer.RepositoryID).Scan(&nameFolded); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Repository{}, ErrNotFound
		}
		return Repository{}, fmt.Errorf("lock repository for transfer acceptance: %w", err)
	}
	var taken bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM repositories
			WHERE id <> $4 AND name_folded = $3
			  AND ((NULLIF($1, '')::uuid IS NOT NULL AND owner_id = NULLIF($1, '')::uuid AND organization_id IS NULL)
			    OR (NULLIF($2, '')::uuid IS NOT NULL AND organization_id = NULLIF($2, '')::uuid))
		)`, transfer.TargetOwnerID, transfer.TargetOrganizationID, nameFolded, transfer.RepositoryID).Scan(&taken); err != nil {
		return Repository{}, fmt.Errorf("check transfer acceptance name: %w", err)
	}
	if taken {
		return Repository{}, ErrNameTaken
	}
	found, err := scanRepository(tx.QueryRowContext(ctx, `
		UPDATE repositories
		SET owner_id = COALESCE(NULLIF($2,'')::uuid, owner_id),
			organization_id = NULLIF($3,'')::uuid, updated_at = NOW()
		WHERE id=$1 RETURNING `+repositoryColumns, transfer.RepositoryID, transfer.TargetOwnerID, transfer.TargetOrganizationID))
	if err != nil {
		if isNameCollision(err) {
			return Repository{}, ErrNameTaken
		}
		return Repository{}, fmt.Errorf("accept repository transfer: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repository_transfers SET status='accepted', updated_at=NOW() WHERE id=$1`, id); err != nil {
		return Repository{}, fmt.Errorf("record accepted repository transfer: %w", err)
	}
	// Ownership moved: assignments whose explicit grant came from the old
	// owner or organization end here, in the transfer's transaction.
	// Direct collaborators keep theirs, because their grant is on the
	// repository itself and survives the move.
	if _, err := assignees.PruneTx(ctx, tx, event, assignees.Scope{
		RepositoryID: transfer.RepositoryID,
	}, "access_revoked"); err != nil {
		return Repository{}, err
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return Repository{}, err
	}
	if err := tx.Commit(); err != nil {
		return Repository{}, fmt.Errorf("commit transfer acceptance: %w", err)
	}
	return found, nil
}

func (s *PostgresStore) DeclineTransfer(ctx context.Context, id string, event audit.Event) error {
	return s.finishTransfer(ctx, id, TransferDeclined, event)
}

func (s *PostgresStore) CancelTransfer(ctx context.Context, id string, event audit.Event) error {
	return s.finishTransfer(ctx, id, TransferCanceled, event)
}

func (s *PostgresStore) finishTransfer(ctx context.Context, id, status string, event audit.Event) error {
	if err := s.requireSchema(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin repository transfer response: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `UPDATE repository_transfers SET status=$2, updated_at=NOW() WHERE id=$1 AND status='pending'`, id, status)
	if err != nil {
		return fmt.Errorf("update repository transfer: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrTransferNotPending
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit repository transfer response: %w", err)
	}
	return nil
}

func scanTransfer(row interface{ Scan(...any) error }) (RepositoryTransfer, error) {
	var transfer RepositoryTransfer
	err := row.Scan(&transfer.ID, &transfer.RepositoryID, &transfer.SourceOwnerID, &transfer.SourceOrganizationID,
		&transfer.TargetOwnerID, &transfer.TargetOrganizationID, &transfer.InitiatedBy, &transfer.Status,
		&transfer.CreatedAt, &transfer.UpdatedAt)
	return transfer, err
}

// ListVisible returns the repositories the viewer may read, filtered before the
// page is taken.
//
// The visibility predicate is part of the WHERE clause, so LIMIT and OFFSET
// apply to rows the viewer is allowed to see. Filtering in Go after the fact
// would return short pages and, worse, would make a hidden repository's position
// observable through the page boundaries.
//
// The parameter list:
//
//	$1 owner filter, NULL for every owner
//	$2 the viewer's account, NULL when anonymous
//	$3 whether the viewer is an instance administrator
//	$4 limit, $5 offset
func (s *PostgresStore) ListVisible(ctx context.Context, query ListQuery) ([]Repository, error) {
	if err := s.requireSchema(ctx); err != nil {
		return nil, err
	}

	var ownerID, organizationID, viewerID any
	if query.OwnerID != "" {
		ownerID = query.OwnerID
	}
	if query.OrganizationID != "" {
		organizationID = query.OrganizationID
	}
	if query.Viewer.UserID != "" {
		viewerID = query.Viewer.UserID
	}
	var installed []string
	if query.Viewer.installation != nil {
		installed = query.Viewer.installation.RepositoryIDs
		if len(installed) == 0 {
			return []Repository{}, nil
		}
	}

	rows, err := s.db.QueryContext(ctx, `
		WITH RECURSIVE viewer_teams(id,parent_team_id,path) AS (
			SELECT t.id,t.parent_team_id,ARRAY[t.id]
			FROM teams t JOIN team_members tm ON tm.team_id=t.id
			WHERE $5::uuid IS NOT NULL AND tm.user_id=$5::uuid
			UNION ALL
			SELECT parent.id,parent.parent_team_id,child.path || parent.id
			FROM teams parent JOIN viewer_teams child ON child.parent_team_id=parent.id
			WHERE NOT parent.id = ANY(child.path)
		)
		SELECT `+repositoryColumns+`
		FROM repositories
		WHERE ($1::uuid IS NULL OR owner_id = $1::uuid)
		  AND ($2::uuid IS NULL OR organization_id = $2::uuid)
		  AND ($3::text = '' OR visibility = $3::text)
		  AND ($4::text = '' OR name_folded LIKE $4::text)
		  AND ($9::text[] IS NULL OR id = ANY($9::text[]::uuid[]))
		  AND (
		        $9::text[] IS NOT NULL
		     OR visibility = 'public'
		     OR ($5::uuid IS NOT NULL AND (
		            owner_id = $5::uuid
		            OR EXISTS (
		                SELECT 1 FROM repository_collaborators c
		                WHERE c.repository_id = repositories.id AND c.user_id = $5::uuid
		            )
		            OR EXISTS (
		                SELECT 1 FROM organization_members om
		                WHERE om.organization_id = repositories.organization_id AND om.user_id = $5::uuid
		            )
		            OR EXISTS (
		                SELECT 1 FROM team_repository_grants tg JOIN viewer_teams vt ON vt.id=tg.team_id
		                WHERE tg.repository_id = repositories.id
		            )
		            OR EXISTS (
		                SELECT 1 FROM repository_collaborators uc
		                WHERE uc.repository_id = repositories.upstream_id AND uc.user_id = $5::uuid
		            )
		            OR EXISTS (
		                SELECT 1 FROM team_repository_grants ug JOIN viewer_teams uv ON uv.id=ug.team_id
		                WHERE ug.repository_id = repositories.upstream_id
		            )
		            OR EXISTS (
		                SELECT 1 FROM repositories upstream
		                WHERE upstream.id = repositories.upstream_id AND (
		                    upstream.owner_id = $5::uuid
		                    OR EXISTS (
		                        SELECT 1 FROM organization_members uom
		                        WHERE uom.organization_id = upstream.organization_id AND uom.user_id = $5::uuid
		                    )
	                )
	            )
		        ))
		     OR $6
		  )
		ORDER BY updated_at DESC, id DESC
		LIMIT $7 OFFSET $8`,
		ownerID, organizationID, string(query.Visibility), query.NameQuery, viewerID, query.Viewer.IsInstanceAdmin, query.Limit, query.Offset, installed)
	if err != nil {
		return nil, fmt.Errorf("list the repositories: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var found []Repository
	for rows.Next() {
		item, err := scanRepository(rows)
		if err != nil {
			return nil, fmt.Errorf("read a repository: %w", err)
		}
		found = append(found, item)
	}
	return found, rows.Err()
}

// ListForks returns fork metadata in a stable newest-first order. The service
// applies the viewer's visibility decision before pagination.
func (s *PostgresStore) ListForks(ctx context.Context, upstreamID string) ([]Fork, error) {
	if err := s.requireSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.id, COALESCE(r.owner_id::text, ''), COALESCE(r.organization_id::text, ''),
		       COALESCE(r.upstream_id::text, ''), r.name, r.description, r.visibility,
		       COALESCE(r.default_branch, ''), r.storage_id, r.archived_at IS NOT NULL,
		       r.is_template, r.created_at, r.updated_at, COALESCE(owner.username, org.login, '')
		FROM repositories r
		LEFT JOIN users owner ON owner.id = r.owner_id
		LEFT JOIN organizations org ON org.id = r.organization_id
		WHERE r.upstream_id = $1
		ORDER BY r.created_at DESC, r.id DESC`, upstreamID)
	if err != nil {
		return nil, fmt.Errorf("list repository forks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	forks := make([]Fork, 0)
	for rows.Next() {
		var fork Fork
		if err := scanRepositoryWithOwner(rows, &fork); err != nil {
			return nil, fmt.Errorf("read a repository fork: %w", err)
		}
		forks = append(forks, fork)
	}
	return forks, rows.Err()
}

func scanRepositoryWithOwner(row interface{ Scan(...any) error }, fork *Fork) error {
	var visibility string
	if err := row.Scan(&fork.Repository.ID, &fork.Repository.OwnerID, &fork.Repository.OrganizationID,
		&fork.Repository.UpstreamID, &fork.Repository.Name, &fork.Repository.Description,
		&visibility, &fork.Repository.DefaultBranch, &fork.Repository.StorageID,
		&fork.Repository.Archived, &fork.Repository.IsTemplate, &fork.Repository.CreatedAt,
		&fork.Repository.UpdatedAt, &fork.Owner); err != nil {
		return err
	}
	fork.Repository.Visibility = Visibility(visibility)
	return nil
}

// SetCollaborator adds or updates a direct grant and records it.
//
// The insert is told apart from the update by `xmax`, which PostgreSQL sets on a
// row that the current statement inserted rather than updated. Doing it that way
// keeps the read and the write in one statement, so the record cannot describe a
// state the row was never in.
func (s *PostgresStore) SetCollaborator(ctx context.Context, repoID, userID string, role Level, events GrantEvents) (bool, error) {
	if err := s.requireSchema(ctx); err != nil {
		return false, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin the grant: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var inserted bool
	err = tx.QueryRowContext(ctx, `
		INSERT INTO repository_collaborators (repository_id, user_id, role)
		VALUES ($1, $2, $3)
		ON CONFLICT (repository_id, user_id)
		DO UPDATE SET role = EXCLUDED.role, updated_at = NOW()
		RETURNING (xmax = 0)`,
		repoID, userID, roleText(role)).Scan(&inserted)
	if err != nil {
		return false, fmt.Errorf("grant repository access: %w", err)
	}

	// The record that matches what happened is the one written, and it is written
	// in this transaction, so a failed record fails the grant.
	event := events.Changed
	if inserted {
		event = events.Added
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit the grant: %w", err)
	}
	return inserted, nil
}

// RemoveCollaborator revokes a direct grant and records the revocation.
func (s *PostgresStore) RemoveCollaborator(ctx context.Context, repoID, userID string, event audit.Event) error {
	if err := s.requireSchema(ctx); err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin the revocation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx,
		"DELETE FROM repository_collaborators WHERE repository_id = $1 AND user_id = $2", repoID, userID)
	if err != nil {
		return fmt.Errorf("revoke repository access: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("revoke repository access: %w", err)
	}
	if affected == 0 {
		// Nothing changed, so nothing is recorded: a record claiming a revocation
		// that did not happen would be worse than no record.
		return ErrNotFound
	}

	// Assignments backed by this grant end with it, in this transaction,
	// unless another explicit grant (organization, team, fork upstream)
	// still covers the account. The scope includes forks below this
	// repository, which inherit the grant being revoked.
	if _, err := assignees.PruneTx(ctx, tx, event, assignees.Scope{
		UserID: userID, RepositoryID: repoID,
	}, "access_revoked"); err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit the revocation: %w", err)
	}
	return nil
}

// Collaborators lists a repository's direct grants.
func (s *PostgresStore) Collaborators(ctx context.Context, repoID string) ([]Collaborator, error) {
	if err := s.requireSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT user_id, role FROM repository_collaborators WHERE repository_id = $1 ORDER BY user_id", repoID)
	if err != nil {
		return nil, fmt.Errorf("list the collaborators: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var found []Collaborator
	for rows.Next() {
		var (
			userID string
			role   string
		)
		if err := rows.Scan(&userID, &role); err != nil {
			return nil, fmt.Errorf("read a collaborator: %w", err)
		}
		level, err := parseRole(role)
		if err != nil {
			return nil, err
		}
		found = append(found, Collaborator{UserID: userID, Role: level})
	}
	return found, rows.Err()
}

// change runs a mutation and its audit record in one transaction.
//
// Every mutation goes through it, which is what makes "a failed audit write
// fails the operation" true by construction rather than by each method
// remembering to do it.
func (s *PostgresStore) change(ctx context.Context, event audit.Event, action string, mutate func(*sql.Tx) (Repository, error)) (Repository, error) {
	if err := s.requireSchema(ctx); err != nil {
		return Repository{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Repository{}, fmt.Errorf("begin %s: %w", action, err)
	}
	defer func() { _ = tx.Rollback() }()

	found, err := mutate(tx)
	if err != nil {
		return Repository{}, err
	}
	if err := audit.Record(ctx, tx, event); err != nil {
		return Repository{}, err
	}
	if err := tx.Commit(); err != nil {
		return Repository{}, fmt.Errorf("%s: %w", action, err)
	}
	return found, nil
}

// requireSchema reports ErrSchemaNotMigrated before any query touches a table
// that may not exist, so an operator gets one actionable error rather than a
// driver error naming a missing relation.
func (s *PostgresStore) requireSchema(ctx context.Context) error {
	var ready bool
	if err := s.access.QueryRowContext(ctx, schemaCheckSQL).Scan(&ready); err != nil {
		return fmt.Errorf("check the repository schema: %w", err)
	}
	if !ready {
		return ErrSchemaNotMigrated
	}
	// The ledger arrives in the same migration as the archive flag, so a schema
	// with one and not the other is not a state the migrations can produce; the
	// check is here because a change without its record is the failure this
	// store exists to prevent.
	var ledger bool
	if err := s.access.QueryRowContext(ctx, auditSchemaCheckSQL).Scan(&ledger); err != nil {
		return fmt.Errorf("check the audit schema: %w", err)
	}
	if !ledger {
		return ErrSchemaNotMigrated
	}
	return nil
}

func scanRepository(row interface{ Scan(...any) error }) (Repository, error) {
	var (
		found      Repository
		visibility string
	)
	if err := row.Scan(
		&found.ID, &found.OwnerID, &found.OrganizationID, &found.UpstreamID, &found.Name, &found.Description, &visibility,
		&found.DefaultBranch, &found.StorageID, &found.Archived, &found.IsTemplate, &found.CreatedAt, &found.UpdatedAt,
	); err != nil {
		return Repository{}, err
	}
	found.Visibility = Visibility(visibility)
	return found, nil
}

// roleText maps a level to its stored role. Only read, write, and admin are
// storable: ownership is the repository's owner_id, not a grant.
func roleText(level Level) string {
	switch level {
	case LevelRead:
		return "read"
	case LevelWrite:
		return "write"
	case LevelAdmin:
		return "admin"
	default:
		// The service refuses anything else before it reaches here, so this is
		// a programming error rather than bad input.
		return "none"
	}
}

func parseRole(role string) (Level, error) {
	switch role {
	case "read":
		return LevelRead, nil
	case "write":
		return LevelWrite, nil
	case "admin":
		return LevelAdmin, nil
	default:
		return LevelNone, fmt.Errorf("stored collaborator role %q is not recognised", role)
	}
}

// mapRepositoryError turns the name-collision constraint into the sentinel a
// caller acts on, and leaves every other failure wrapped.
func mapRepositoryError(err error, action string) error {
	if isNameCollision(err) {
		return ErrNameTaken
	}
	return fmt.Errorf("%s: %w", action, err)
}

func isNameCollision(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && strings.Contains(pgErr.ConstraintName, "name_folded")
}
