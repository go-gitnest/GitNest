package issues_test

import (
	"context"
	"errors"
	"testing"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/issues"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// The strict eligibility matrix and the revocation cleanup, against
// PostgreSQL. These are properties of the SQL predicate and of the
// revoking transactions, so a fake cannot assert them.

func assign(t *testing.T, w *world, actor repository.Principal, repoID string, number int64, userID string) error {
	t.Helper()
	_, _, err := w.service.Assign(context.Background(), issues.AssignInput{
		Actor: actor, RepositoryID: repoID, Number: number, UserID: userID,
	})
	return err
}

func assigneeIDs(t *testing.T, w *world, actor repository.Principal, repoID string, number int64) []string {
	t.Helper()
	assignees, err := w.service.Assignees(context.Background(), issues.AssigneesInput{
		Actor: actor, RepositoryID: repoID, Number: number,
	})
	if err != nil {
		t.Fatalf("Assignees: %v", err)
	}
	ids := make([]string, 0, len(assignees))
	for _, assignee := range assignees {
		ids = append(ids, assignee.UserID)
	}
	return ids
}

func TestOnlyExplicitGrantsAreAssignable(t *testing.T) {
	for _, visibility := range []repository.Visibility{repository.VisibilityPublic, repository.VisibilityPrivate} {
		t.Run(string(visibility), func(t *testing.T) {
			w := newWorld(t, visibility)
			ctx := context.Background()
			repos := repository.NewService(repository.NewPostgresStore(w.db))
			issue := w.open(w.owner, "who is responsible")

			// The owner holds an explicit grant by ownership.
			if err := assign(t, w, w.owner, w.repoID, issue.Number, w.ownerID); err != nil {
				t.Fatalf("assign the owner: %v", err)
			}
			// A stranger is not assignable. On the public repository they
			// can read every issue; that read access is exactly what the
			// strict rule refuses to count.
			if err := assign(t, w, w.owner, w.repoID, issue.Number, w.otherID); !errors.Is(err, issues.ErrAssigneeIneligible) {
				t.Fatalf("assign a stranger = %v, want ErrAssigneeIneligible", err)
			}
			// A direct collaborator at read level is assignable.
			if _, err := repos.GrantAccess(ctx, repository.GrantInput{
				Actor: w.owner, RepoID: w.repoID, UserID: w.otherID, Role: repository.LevelRead,
			}); err != nil {
				t.Fatalf("grant read: %v", err)
			}
			if err := assign(t, w, w.owner, w.repoID, issue.Number, w.otherID); err != nil {
				t.Fatalf("assign a read collaborator: %v", err)
			}
			// An instance administrator with no grant on this repository
			// is not assignable by oversight alone.
			admin, err := insertAccount(ctx, w.db, "operator")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.db.ExecContext(ctx, `UPDATE users SET is_admin = TRUE WHERE id = $1`, admin.ID); err != nil {
				t.Fatal(err)
			}
			if err := assign(t, w, w.owner, w.repoID, issue.Number, admin.ID); !errors.Is(err, issues.ErrAssigneeIneligible) {
				t.Fatalf("assign an instance admin = %v, want ErrAssigneeIneligible", err)
			}
			// A disabled collaborator is not assignable.
			disabled, err := insertAccount(ctx, w.db, "disabled")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := repos.GrantAccess(ctx, repository.GrantInput{
				Actor: w.owner, RepoID: w.repoID, UserID: disabled.ID, Role: repository.LevelWrite,
			}); err != nil {
				t.Fatalf("grant write: %v", err)
			}
			if _, err := w.db.ExecContext(ctx, `UPDATE users SET status = 'disabled' WHERE id = $1`, disabled.ID); err != nil {
				t.Fatal(err)
			}
			if err := assign(t, w, w.owner, w.repoID, issue.Number, disabled.ID); !errors.Is(err, issues.ErrAssigneeIneligible) {
				t.Fatalf("assign a disabled collaborator = %v, want ErrAssigneeIneligible", err)
			}
		})
	}
}

func TestRevokingAccessRemovesTheAssignmentAndRestoringDoesNotRestoreIt(t *testing.T) {
	w := newWorld(t, repository.VisibilityPublic)
	ctx := context.Background()
	repos := repository.NewService(repository.NewPostgresStore(w.db))
	issue := w.open(w.owner, "revoke me")
	if _, err := repos.GrantAccess(ctx, repository.GrantInput{
		Actor: w.owner, RepoID: w.repoID, UserID: w.otherID, Role: repository.LevelWrite,
	}); err != nil {
		t.Fatal(err)
	}
	if err := assign(t, w, w.owner, w.repoID, issue.Number, w.otherID); err != nil {
		t.Fatalf("assign: %v", err)
	}

	if err := repos.RevokeAccess(ctx, repository.RevokeInput{
		Actor: w.owner, RepoID: w.repoID, UserID: w.otherID,
	}); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if ids := assigneeIDs(t, w, w.owner, w.repoID, issue.Number); len(ids) != 0 {
		t.Fatalf("assignees after revocation = %v, want none", ids)
	}

	// The timeline records the removal, naming the assignee and the actor
	// whose revocation caused it.
	timeline, err := w.service.Timeline(ctx, issues.TimelineInput{
		GetInput: issues.GetInput{Actor: w.owner, RepositoryID: w.repoID, Number: issue.Number},
		Page:     1, PerPage: 30,
	})
	if err != nil {
		t.Fatalf("Timeline: %v", err)
	}
	var sawAssigned, sawUnassigned bool
	for _, event := range timeline.Events {
		switch event.Action {
		case "issue.assigned":
			sawAssigned = event.AssigneeName == "other"
		case "issue.unassigned":
			sawUnassigned = event.AssigneeName == "other" && event.ActorName == "owner"
		}
	}
	if !sawAssigned || !sawUnassigned {
		t.Fatalf("timeline = %+v, want assigned and unassigned naming other", timeline.Events)
	}
	var reason string
	if err := w.db.QueryRowContext(ctx, `
		SELECT detail->>'reason' FROM audit_events
		WHERE action = 'issue.unassigned' AND scope_id = $1`, issue.ID).Scan(&reason); err != nil || reason != "access_revoked" {
		t.Fatalf("unassigned reason = %q, %v", reason, err)
	}

	// Restoring the grant does not restore the assignment.
	if _, err := repos.GrantAccess(ctx, repository.GrantInput{
		Actor: w.owner, RepoID: w.repoID, UserID: w.otherID, Role: repository.LevelWrite,
	}); err != nil {
		t.Fatal(err)
	}
	if ids := assigneeIDs(t, w, w.owner, w.repoID, issue.Number); len(ids) != 0 {
		t.Fatalf("assignees after restoring access = %v, want none", ids)
	}
	// A fresh assignment works.
	if err := assign(t, w, w.owner, w.repoID, issue.Number, w.otherID); err != nil {
		t.Fatalf("re-assign: %v", err)
	}
}

func TestTemplateAssigneesSkipTheIneligibleAndNeverBlockCreation(t *testing.T) {
	w := newWorld(t, repository.VisibilityPublic)
	ctx := context.Background()
	repos := repository.NewService(repository.NewPostgresStore(w.db))
	if _, err := repos.GrantAccess(ctx, repository.GrantInput{
		Actor: w.owner, RepoID: w.repoID, UserID: w.otherID, Role: repository.LevelRead,
	}); err != nil {
		t.Fatal(err)
	}
	stranger, err := insertAccount(ctx, w.db, "stranger")
	if err != nil {
		t.Fatal(err)
	}
	_ = stranger

	// The creator is a public-repository reader with no write access; the
	// template still routes to the eligible collaborator, and the stranger
	// and the unknown name are skipped without failing creation.
	created, err := w.service.Create(ctx, issues.CreateInput{
		Actor: w.other, RepositoryID: w.repoID, Title: "from a template",
		TemplateAssignees: []string{"stranger", "no-such-account", "other", "owner"},
	})
	if err != nil {
		t.Fatalf("Create with template assignees: %v", err)
	}
	ids := assigneeIDs(t, w, w.owner, w.repoID, created.Number)
	if len(ids) != 2 {
		t.Fatalf("template assignees = %v, want the collaborator and the owner", ids)
	}
}

func TestOrganizationAndTeamGrantsAreAssignableAndRevocable(t *testing.T) {
	w := newWorld(t, repository.VisibilityPrivate)
	ctx := context.Background()
	orgs := organizations.NewService(organizations.NewPostgresStore(w.db))
	repos := repository.NewService(repository.NewPostgresStore(w.db)).WithOrganizationAccess(orgs)
	service := issues.NewService(repos, issues.NewPostgresStore(w.db))
	w.service = service

	org, err := orgs.Create(ctx, organizations.CreateInput{Actor: w.owner, Login: "acme"})
	if err != nil {
		t.Fatalf("create organization: %v", err)
	}
	repo, err := repos.Create(ctx, repository.CreateInput{
		Actor: w.owner, OwnerID: w.ownerID, OrganizationID: org.ID,
		Name: "org-repo", Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatalf("create organization repository: %v", err)
	}
	issue, err := service.Create(ctx, issues.CreateInput{Actor: w.owner, RepositoryID: repo.ID, Title: "org issue"})
	if err != nil {
		t.Fatalf("create issue: %v", err)
	}

	// A non-member is not assignable to an organization repository.
	if err := assign(t, w, w.owner, repo.ID, issue.Number, w.otherID); !errors.Is(err, issues.ErrAssigneeIneligible) {
		t.Fatalf("assign a non-member = %v, want ErrAssigneeIneligible", err)
	}
	// Organization membership alone is an explicit grant.
	if err := orgs.AddMember(ctx, organizations.MemberInput{
		Actor: w.owner, OrganizationID: org.ID, UserID: w.otherID, Role: organizations.RoleMember,
	}); err != nil {
		t.Fatalf("add member: %v", err)
	}
	if err := assign(t, w, w.owner, repo.ID, issue.Number, w.otherID); err != nil {
		t.Fatalf("assign an organization member: %v", err)
	}
	// Removing the member removes the assignment.
	if err := orgs.RemoveMember(ctx, organizations.MemberInput{
		Actor: w.owner, OrganizationID: org.ID, UserID: w.otherID,
	}); err != nil {
		t.Fatalf("remove member: %v", err)
	}
	if ids := assigneeIDs(t, w, w.owner, repo.ID, issue.Number); len(ids) != 0 {
		t.Fatalf("assignees after member removal = %v, want none", ids)
	}

	// A team grant makes a team member assignable even without organization
	// membership rows the service would require; the row is inserted
	// directly to isolate the team path, which is how the permission
	// service resolves it. A child team inherits its parent team's grant.
	parent, err := orgs.CreateTeam(ctx, organizations.TeamCreateInput{
		Actor: w.owner, OrganizationID: org.ID, Name: "parent", Visibility: organizations.TeamVisibilityClosed,
	})
	if err != nil {
		t.Fatalf("create parent team: %v", err)
	}
	child, err := orgs.CreateTeam(ctx, organizations.TeamCreateInput{
		Actor: w.owner, OrganizationID: org.ID, Name: "child", Visibility: organizations.TeamVisibilityClosed,
		ParentTeamID: parent.ID,
	})
	if err != nil {
		t.Fatalf("create child team: %v", err)
	}
	if err := orgs.GrantTeamRepository(ctx, organizations.TeamRepositoryInput{
		Actor: w.owner, TeamID: parent.ID, RepositoryID: repo.ID, Role: repository.LevelRead,
	}); err != nil {
		t.Fatalf("grant team repository: %v", err)
	}
	if _, err := w.db.ExecContext(ctx,
		`INSERT INTO team_members (team_id, user_id, role) VALUES ($1, $2, 'member')`,
		child.ID, w.otherID); err != nil {
		t.Fatal(err)
	}
	if err := assign(t, w, w.owner, repo.ID, issue.Number, w.otherID); err != nil {
		t.Fatalf("assign through an inherited team grant: %v", err)
	}
	// Detaching the child from its parent drops the inherited grant and
	// the assignment with it.
	if err := orgs.SetTeamParent(ctx, organizations.TeamParentInput{
		Actor: w.owner, TeamID: child.ID, ParentTeamID: "",
	}); err != nil {
		t.Fatalf("detach child team: %v", err)
	}
	if ids := assigneeIDs(t, w, w.owner, repo.ID, issue.Number); len(ids) != 0 {
		t.Fatalf("assignees after reparenting = %v, want none", ids)
	}

	// Reattach, re-assign, then revoke the team grant itself.
	if err := orgs.SetTeamParent(ctx, organizations.TeamParentInput{
		Actor: w.owner, TeamID: child.ID, ParentTeamID: parent.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := assign(t, w, w.owner, repo.ID, issue.Number, w.otherID); err != nil {
		t.Fatalf("re-assign through team grant: %v", err)
	}
	if err := orgs.RevokeTeamRepository(ctx, organizations.TeamRepositoryInput{
		Actor: w.owner, TeamID: parent.ID, RepositoryID: repo.ID,
	}); err != nil {
		t.Fatalf("revoke team grant: %v", err)
	}
	if ids := assigneeIDs(t, w, w.owner, repo.ID, issue.Number); len(ids) != 0 {
		t.Fatalf("assignees after team grant revocation = %v, want none", ids)
	}

	// Grant again, re-assign, then remove the team member.
	if err := orgs.GrantTeamRepository(ctx, organizations.TeamRepositoryInput{
		Actor: w.owner, TeamID: parent.ID, RepositoryID: repo.ID, Role: repository.LevelRead,
	}); err != nil {
		t.Fatal(err)
	}
	if err := assign(t, w, w.owner, repo.ID, issue.Number, w.otherID); err != nil {
		t.Fatal(err)
	}
	if err := orgs.RemoveTeamMember(ctx, organizations.TeamMemberInput{
		Actor: w.owner, TeamID: child.ID, UserID: w.otherID,
	}); err != nil {
		t.Fatalf("remove team member: %v", err)
	}
	if ids := assigneeIDs(t, w, w.owner, repo.ID, issue.Number); len(ids) != 0 {
		t.Fatalf("assignees after team member removal = %v, want none", ids)
	}

	// And deleting a granted team removes assignments backed by it.
	if _, err := w.db.ExecContext(ctx,
		`INSERT INTO team_members (team_id, user_id, role) VALUES ($1, $2, 'member')`,
		parent.ID, w.otherID); err != nil {
		t.Fatal(err)
	}
	if err := assign(t, w, w.owner, repo.ID, issue.Number, w.otherID); err != nil {
		t.Fatal(err)
	}
	if err := orgs.DeleteTeam(ctx, w.owner, parent.ID, audit.RequestContext{}); err != nil {
		t.Fatalf("delete team: %v", err)
	}
	if ids := assigneeIDs(t, w, w.owner, repo.ID, issue.Number); len(ids) != 0 {
		t.Fatalf("assignees after team deletion = %v, want none", ids)
	}
}

func TestIssueTransferKeepsOnlyDestinationEligibleAssignees(t *testing.T) {
	w := newWorld(t, repository.VisibilityPrivate)
	ctx := context.Background()
	repos := repository.NewService(repository.NewPostgresStore(w.db))
	dest, err := repos.Create(ctx, repository.CreateInput{
		Actor: w.owner, OwnerID: w.ownerID, Name: "dest", Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	issue := w.open(w.owner, "move me")
	// other collaborates on the source only; the owner is eligible at both
	// ends.
	if _, err := repos.GrantAccess(ctx, repository.GrantInput{
		Actor: w.owner, RepoID: w.repoID, UserID: w.otherID, Role: repository.LevelWrite,
	}); err != nil {
		t.Fatal(err)
	}
	if err := assign(t, w, w.owner, w.repoID, issue.Number, w.otherID); err != nil {
		t.Fatal(err)
	}
	if err := assign(t, w, w.owner, w.repoID, issue.Number, w.ownerID); err != nil {
		t.Fatal(err)
	}
	moved, err := w.service.Transfer(ctx, issues.TransferInput{
		Actor: w.owner, RepositoryID: w.repoID, Number: issue.Number, DestinationRepositoryID: dest.ID,
	})
	if err != nil {
		t.Fatalf("Transfer: %v", err)
	}
	ids := assigneeIDs(t, w, w.owner, dest.ID, moved.Issue.Number)
	if len(ids) != 1 || ids[0] != w.ownerID {
		t.Fatalf("assignees after transfer = %v, want only the owner", ids)
	}
}

func TestRepositoryTransferPrunesTheOldOwnersAssignments(t *testing.T) {
	w := newWorld(t, repository.VisibilityPrivate)
	ctx := context.Background()
	repos := repository.NewService(repository.NewPostgresStore(w.db))
	issue := w.open(w.owner, "change hands")
	if _, err := repos.GrantAccess(ctx, repository.GrantInput{
		Actor: w.owner, RepoID: w.repoID, UserID: w.otherID, Role: repository.LevelWrite,
	}); err != nil {
		t.Fatal(err)
	}
	// A second collaborator whose grant survives the transfer.
	keeper, err := insertAccount(ctx, w.db, "keeper")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repos.GrantAccess(ctx, repository.GrantInput{
		Actor: w.owner, RepoID: w.repoID, UserID: keeper.ID, Role: repository.LevelRead,
	}); err != nil {
		t.Fatal(err)
	}
	if err := assign(t, w, w.owner, w.repoID, issue.Number, w.ownerID); err != nil {
		t.Fatal(err)
	}
	if err := assign(t, w, w.owner, w.repoID, issue.Number, keeper.ID); err != nil {
		t.Fatal(err)
	}
	transfer, err := repos.InitiateTransfer(ctx, repository.TransferInput{
		Actor: w.owner, RepoID: w.repoID, TargetOwnerID: w.otherID,
	})
	if err != nil {
		t.Fatalf("InitiateTransfer: %v", err)
	}
	if _, err := repos.AcceptTransfer(ctx, repository.TransferActionInput{
		Actor: w.other, TransferID: transfer.ID,
	}); err != nil {
		t.Fatalf("AcceptTransfer: %v", err)
	}
	ids := assigneeIDs(t, w, w.other, w.repoID, issue.Number)
	if len(ids) != 1 || ids[0] != keeper.ID {
		t.Fatalf("assignees after repository transfer = %v, want only the surviving collaborator", ids)
	}
}

func TestForkInheritsUpstreamEligibilityAndRevocation(t *testing.T) {
	w := newWorld(t, repository.VisibilityPrivate)
	ctx := context.Background()
	repos := repository.NewService(repository.NewPostgresStore(w.db))
	fork, err := repos.Create(ctx, repository.CreateInput{
		Actor: w.owner, OwnerID: w.ownerID, Name: "fork", Visibility: repository.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.ExecContext(ctx,
		`UPDATE repositories SET upstream_id = $1 WHERE id = $2`, w.repoID, fork.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repos.GrantAccess(ctx, repository.GrantInput{
		Actor: w.owner, RepoID: w.repoID, UserID: w.otherID, Role: repository.LevelRead,
	}); err != nil {
		t.Fatal(err)
	}
	issue, err := w.service.Create(ctx, issues.CreateInput{
		Actor: w.owner, RepositoryID: fork.ID, Title: "fork issue",
	})
	if err != nil {
		t.Fatal(err)
	}
	// The upstream grant makes the account assignable on the fork, as it
	// makes the fork readable to them.
	if err := assign(t, w, w.owner, fork.ID, issue.Number, w.otherID); err != nil {
		t.Fatalf("assign through upstream inheritance: %v", err)
	}
	// Revoking the upstream grant removes the fork assignment too.
	if err := repos.RevokeAccess(ctx, repository.RevokeInput{
		Actor: w.owner, RepoID: w.repoID, UserID: w.otherID,
	}); err != nil {
		t.Fatal(err)
	}
	if ids := assigneeIDs(t, w, w.owner, fork.ID, issue.Number); len(ids) != 0 {
		t.Fatalf("fork assignees after upstream revocation = %v, want none", ids)
	}
}

func TestListingByAssigneeAgainstTheDatabase(t *testing.T) {
	w := newWorld(t, repository.VisibilityPublic)
	ctx := context.Background()
	repos := repository.NewService(repository.NewPostgresStore(w.db))
	if _, err := repos.GrantAccess(ctx, repository.GrantInput{
		Actor: w.owner, RepoID: w.repoID, UserID: w.otherID, Role: repository.LevelRead,
	}); err != nil {
		t.Fatal(err)
	}
	assigned := w.open(w.owner, "assigned")
	w.open(w.owner, "unassigned")
	if err := assign(t, w, w.owner, w.repoID, assigned.Number, w.otherID); err != nil {
		t.Fatal(err)
	}
	page, err := w.service.List(ctx, issues.ListInput{
		Actor: w.owner, RepositoryID: w.repoID, AssigneeID: w.otherID,
	})
	if err != nil || len(page.Issues) != 1 || page.Issues[0].Number != assigned.Number {
		t.Fatalf("List by assignee = %v, %v", page.Issues, err)
	}
	page, err = w.service.List(ctx, issues.ListInput{
		Actor: w.owner, RepositoryID: w.repoID, NoAssignee: true,
	})
	if err != nil || len(page.Issues) != 1 || page.Issues[0].Number == assigned.Number {
		t.Fatalf("List with no assignee = %v, %v", page.Issues, err)
	}
}
