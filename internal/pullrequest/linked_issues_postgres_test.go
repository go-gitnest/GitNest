package pullrequest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/identity"
	"github.com/go-gitnest/GitNest/internal/issues"
	"github.com/go-gitnest/GitNest/internal/notifications"
	"github.com/go-gitnest/GitNest/internal/organizations"
	"github.com/go-gitnest/GitNest/internal/platform/postgrestest"
	"github.com/go-gitnest/GitNest/internal/references"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

type linkedOwnersFake map[string]identity.User

func (f linkedOwnersFake) OwnerByUsername(_ context.Context, name string) (identity.User, error) {
	if user, ok := f[name]; ok {
		return user, nil
	}
	return identity.User{}, identity.ErrInvalidCredentials
}

func TestPostgresLinkedIssuesClosing(t *testing.T) {
	db := postgrestest.NewSchema(t).Client.DB
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	addUser := func(name string) repository.Principal {
		t.Helper()
		id := uuid.NewString()
		if _, err := db.ExecContext(ctx, `
			INSERT INTO users (id, username, username_folded, email, password_hash)
			VALUES ($1, $2, $2, $3, 'unused')`, id, name, name+"@example.com"); err != nil {
			t.Fatal(err)
		}
		return repository.User(id, false)
	}
	owner, someone, reader := addUser("owner"), addUser("someone"), addUser("reader")
	repos := repository.NewService(repository.NewPostgresStore(db))
	createRepo := func(actor repository.Principal, name string) repository.Repository {
		t.Helper()
		repo, err := repos.Create(ctx, repository.CreateInput{
			Actor: actor, OwnerID: actor.UserID, Name: name, Visibility: repository.VisibilityPrivate,
		})
		if err != nil {
			t.Fatal(err)
		}
		return repo
	}
	mainRepo := createRepo(owner, "main-repo")
	writeRepo := createRepo(owner, "write-repo")
	readRepo := createRepo(someone, "read-repo")
	secretRepo := createRepo(someone, "secret-repo")
	if _, err := db.ExecContext(ctx,
		`UPDATE repositories SET default_branch = 'main' WHERE id = $1`, mainRepo.ID); err != nil {
		t.Fatal(err)
	}
	grant := func(actor repository.Principal, repoID, userID string, role repository.Level) {
		t.Helper()
		if _, err := repos.GrantAccess(ctx, repository.GrantInput{
			Actor: actor, RepoID: repoID, UserID: userID, Role: role,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// The merging actor may read read-repo but not write it; reader may
	// read the main repository and nothing else.
	grant(someone, readRepo.ID, owner.UserID, repository.LevelRead)
	grant(owner, mainRepo.ID, reader.UserID, repository.LevelRead)

	issueService := issues.NewService(repos, issues.NewPostgresStore(db))
	openIssue := func(actor repository.Principal, repoID, title string) issues.Issue {
		t.Helper()
		issue, err := issueService.Create(ctx, issues.CreateInput{
			Actor: actor, RepositoryID: repoID, Title: title,
		})
		if err != nil {
			t.Fatal(err)
		}
		return issue
	}
	keyword := openIssue(owner, mainRepo.ID, "closed by keyword")
	alreadyClosed := openIssue(owner, mainRepo.ID, "already closed")
	codeBlock := openIssue(owner, mainRepo.ID, "keyword in a code block")
	plain := openIssue(owner, mainRepo.ID, "plain mention")
	nonDefault := openIssue(owner, mainRepo.ID, "linked to a non-default merge")
	explicit := openIssue(owner, mainRepo.ID, "closed by explicit link")
	crossWrite := openIssue(owner, writeRepo.ID, "cross-repository with write")
	crossRead := openIssue(someone, readRepo.ID, "cross-repository read only")
	secret := openIssue(someone, secretRepo.ID, "private target")
	if _, err := issueService.Close(ctx, issues.CloseInput{
		Actor: owner, RepositoryID: mainRepo.ID, Number: alreadyClosed.Number,
	}); err != nil {
		t.Fatal(err)
	}

	git := newMergeGitFixture(t, mainRepo.StorageID, mainRepo.StorageID, false)
	git.git(t, git.basePath, "", "update-ref", "refs/heads/develop", git.base)
	// Notifications are wired as the application wires them, so a
	// merge closure fans out inside the merge transaction.
	store := NewPostgresStore(db).WithNotifications(notifications.NewService(db,
		func(tx *sql.Tx) notifications.RepositoryAccess {
			return repository.NewService(repository.NewPostgresStore(db).WithAccessTransaction(tx)).
				WithOrganizationAccess(organizations.NewService(organizations.NewPostgresStore(db).WithAccessTransaction(tx)))
		}))
	refs := references.NewService(linkedOwnersFake{
		"owner":   {ID: owner.UserID, Username: "owner", Status: identity.StatusActive},
		"someone": {ID: someone.UserID, Username: "someone", Status: identity.StatusActive},
	}, repos)
	lifecycle := NewLifecycleService(repos, store, &lifecycleComparisonFake{comparison: Comparison{
		BaseOID: git.base, HeadOID: git.head, MergeBaseOID: git.common,
	}}).WithReferences(refs)

	body := func(plainMention string) string {
		return fmt.Sprintf("Fixes #%d. Fixes owner/write-repo#%d.\n\n%s\n\n```\nfixes #%d\n```\n\nFixes #%d. Fixes someone/secret-repo#%d.",
			keyword.Number, crossWrite.Number, plainMention, codeBlock.Number,
			alreadyClosed.Number, secret.Number)
	}
	pr, err := lifecycle.Create(ctx, CreateInput{
		Actor: owner, RepositoryID: mainRepo.ID, BaseRef: "main", HeadRef: "feature",
		Title: "Close the linked issues", Body: body(fmt.Sprintf("See #%d.", plain.Number)),
	})
	if err != nil {
		t.Fatal(err)
	}
	developPR, err := lifecycle.Create(ctx, CreateInput{
		Actor: owner, RepositoryID: mainRepo.ID, BaseRef: "develop", HeadRef: "feature",
		Title: "Merge into develop", Body: fmt.Sprintf("Fixes #%d.", nonDefault.Number),
	})
	if err != nil {
		t.Fatal(err)
	}

	link := func(actor repository.Principal, number int64, repoID string, issueNumber int64) (LinkedIssue, error) {
		return lifecycle.LinkIssue(ctx, LinkIssueInput{
			Actor: actor, RepositoryID: mainRepo.ID, Number: number,
			IssueRepositoryID: repoID, IssueNumber: issueNumber,
		})
	}
	if _, err := link(owner, pr.Number, mainRepo.ID, explicit.Number); err != nil {
		t.Fatal(err)
	}
	if _, err := link(owner, pr.Number, readRepo.ID, crossRead.Number); err != nil {
		t.Fatal(err)
	}
	// Denied paths: a reader cannot use the sidebar, a private target
	// is indistinguishable from a missing one, and a pull-request
	// number is not an issue.
	if _, err := link(reader, pr.Number, mainRepo.ID, plain.Number); !errors.Is(err, ErrForbidden) {
		t.Fatalf("reader linking = %v, want %v", err, ErrForbidden)
	}
	if _, err := link(owner, pr.Number, secretRepo.ID, secret.Number); !errors.Is(err, ErrNotFound) {
		t.Fatalf("private target linking = %v, want %v", err, ErrNotFound)
	}
	if _, err := link(owner, pr.Number, mainRepo.ID, developPR.Number); !errors.Is(err, ErrNotFound) {
		t.Fatalf("linking a pull-request number = %v, want %v", err, ErrNotFound)
	}
	if _, err := link(owner, pr.Number, mainRepo.ID, 9999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("linking a missing issue = %v, want %v", err, ErrNotFound)
	}
	// Linking and unlinking an explicit-only relationship round-trips;
	// a second unlink has nothing to withdraw.
	if _, err := link(owner, pr.Number, mainRepo.ID, codeBlock.Number); err != nil {
		t.Fatal(err)
	}
	unlinkPlain := UnlinkIssueInput{
		Actor: owner, RepositoryID: mainRepo.ID, Number: pr.Number,
		IssueRepositoryID: mainRepo.ID, IssueNumber: codeBlock.Number,
	}
	if err := lifecycle.UnlinkIssue(ctx, unlinkPlain); err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.UnlinkIssue(ctx, unlinkPlain); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second unlink = %v, want %v", err, ErrNotFound)
	}

	listed := func(actor repository.Principal) map[string]LinkedIssue {
		t.Helper()
		links, err := lifecycle.ListLinkedIssues(ctx, GetInput{
			Actor: actor, RepositoryID: mainRepo.ID, Number: pr.Number,
		})
		if err != nil {
			t.Fatal(err)
		}
		byKey := make(map[string]LinkedIssue, len(links))
		for _, entry := range links {
			byKey[fmt.Sprintf("%s#%d", entry.RepositoryID, entry.Number)] = entry
		}
		return byKey
	}
	links := listed(owner)
	for _, want := range []struct {
		repoID string
		number int64
	}{
		{mainRepo.ID, keyword.Number}, {writeRepo.ID, crossWrite.Number},
		{mainRepo.ID, alreadyClosed.Number}, {mainRepo.ID, explicit.Number},
		{readRepo.ID, crossRead.Number},
	} {
		if _, ok := links[fmt.Sprintf("%s#%d", want.repoID, want.number)]; !ok {
			t.Errorf("linked issues missing %s#%d: %+v", want.repoID, want.number, links)
		}
	}
	for _, unwanted := range []int64{codeBlock.Number, plain.Number} {
		if _, ok := links[fmt.Sprintf("%s#%d", mainRepo.ID, unwanted)]; ok {
			t.Errorf("issue #%d listed as linked, want plain/code mentions excluded", unwanted)
		}
	}
	if _, ok := links[fmt.Sprintf("%s#%d", secretRepo.ID, secret.Number)]; ok {
		t.Error("an unreadable qualified keyword was recorded")
	}
	// The reader sees only the links in repositories they can read.
	readerLinks := listed(reader)
	if _, ok := readerLinks[fmt.Sprintf("%s#%d", writeRepo.ID, crossWrite.Number)]; ok {
		t.Error("reader saw a linked issue in a private repository")
	}
	if _, ok := readerLinks[fmt.Sprintf("%s#%d", mainRepo.ID, keyword.Number)]; !ok {
		t.Error("reader did not see the same-repository linked issue")
	}

	// Editing a keyword in and back out moves the closing intent with
	// the body; the explicit link is untouched either way.
	editedBody := body(fmt.Sprintf("Fixes #%d.", plain.Number))
	pr, err = lifecycle.Edit(ctx, EditInput{
		Actor: owner, RepositoryID: mainRepo.ID, Number: pr.Number,
		Body: &editedBody, ExpectedVersion: pr.Version,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := listed(owner)[fmt.Sprintf("%s#%d", mainRepo.ID, plain.Number)]; !ok {
		t.Fatal("edited-in keyword did not link the issue")
	}
	restoredBody := body(fmt.Sprintf("See #%d.", plain.Number))
	pr, err = lifecycle.Edit(ctx, EditInput{
		Actor: owner, RepositoryID: mainRepo.ID, Number: pr.Number,
		Body: &restoredBody, ExpectedVersion: pr.Version,
	})
	if err != nil {
		t.Fatal(err)
	}
	links = listed(owner)
	if _, ok := links[fmt.Sprintf("%s#%d", mainRepo.ID, plain.Number)]; ok {
		t.Fatal("edited-out keyword still links the issue")
	}
	if entry, ok := links[fmt.Sprintf("%s#%d", mainRepo.ID, explicit.Number)]; !ok || !entry.Explicit {
		t.Fatalf("explicit link after body edits = %+v, %v", entry, ok)
	}

	// Clearing every reference out of a body withdraws every
	// body-derived mark, including through the empty target set.
	scratch, err := lifecycle.Create(ctx, CreateInput{
		Actor: owner, RepositoryID: mainRepo.ID, BaseRef: "main", HeadRef: "feature",
		Title: "Scratch", Body: fmt.Sprintf("Fixes #%d.", plain.Number),
	})
	if err != nil {
		t.Fatal(err)
	}
	cleared := "No references any more."
	if _, err := lifecycle.Edit(ctx, EditInput{
		Actor: owner, RepositoryID: mainRepo.ID, Number: scratch.Number,
		Body: &cleared, ExpectedVersion: scratch.Version,
	}); err != nil {
		t.Fatal(err)
	}
	scratchLinks, err := lifecycle.ListLinkedIssues(ctx, GetInput{
		Actor: owner, RepositoryID: mainRepo.ID, Number: scratch.Number,
	})
	if err != nil || len(scratchLinks) != 0 {
		t.Fatalf("links after clearing the body = %+v, %v", scratchLinks, err)
	}

	mergeService := NewMergeService(repos, store, git.runner, git.layout)
	merge := func(number int64) PullRequest {
		t.Helper()
		for range 3 {
			if err := NewMergeabilityWorker(mergeService).ProcessOnce(ctx); err != nil {
				t.Fatal(err)
			}
		}
		merged, err := mergeService.Merge(ctx, mergeTestInput(owner, mainRepo.ID, number))
		if err != nil {
			t.Fatal(err)
		}
		return merged
	}
	state := func(repoID string, number int64) string {
		t.Helper()
		var found string
		if err := db.QueryRowContext(ctx, `
			SELECT issue.state AS issue_state FROM issues AS issue
			WHERE issue.repository_id = $1 AND issue.number = $2`, repoID, number).Scan(&found); err != nil {
			t.Fatal(err)
		}
		return found
	}

	// A merge into a non-default branch records the link and closes
	// nothing.
	merge(developPR.Number)
	if got := state(mainRepo.ID, nonDefault.Number); got != "open" {
		t.Fatalf("non-default merge closed its linked issue: state = %s", got)
	}

	merge(pr.Number)
	for _, tc := range []struct {
		name   string
		repoID string
		number int64
		want   string
	}{
		{"keyword", mainRepo.ID, keyword.Number, "closed"},
		{"explicit", mainRepo.ID, explicit.Number, "closed"},
		{"cross-repository with write", writeRepo.ID, crossWrite.Number, "closed"},
		{"cross-repository read only", readRepo.ID, crossRead.Number, "open"},
		{"already closed", mainRepo.ID, alreadyClosed.Number, "closed"},
		{"code block keyword", mainRepo.ID, codeBlock.Number, "open"},
		{"plain mention", mainRepo.ID, plain.Number, "open"},
		{"non-default link", mainRepo.ID, nonDefault.Number, "open"},
		{"private keyword target", secretRepo.ID, secret.Number, "open"},
	} {
		if got := state(tc.repoID, tc.number); got != tc.want {
			t.Errorf("%s issue state = %s, want %s", tc.name, got, tc.want)
		}
	}

	// The closure names the pull request that caused it, exactly once,
	// and an issue the merge did not close carries no such record.
	closedEvents := func(repoID string, number int64) []int64 {
		t.Helper()
		rows, err := db.QueryContext(ctx, `
			SELECT COALESCE((event.detail #>> '{closed_by_pull_request,number}')::bigint, 0) AS closing_pr_number
			FROM audit_events AS event
			JOIN issues AS issue ON issue.id = event.scope_id
			WHERE event.scope_type = 'issue' AND event.action = $1
			  AND issue.repository_id = $2 AND issue.number = $3
			ORDER BY event.created_at, event.id`, audit.ActionIssueClosed, repoID, number)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var closing []int64
		for rows.Next() {
			var closingPR int64
			if err := rows.Scan(&closingPR); err != nil {
				t.Fatal(err)
			}
			closing = append(closing, closingPR)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return closing
	}
	if got := closedEvents(mainRepo.ID, keyword.Number); len(got) != 1 || got[0] != pr.Number {
		t.Errorf("keyword issue closures = %v, want one naming pull request %d", got, pr.Number)
	}
	if got := closedEvents(writeRepo.ID, crossWrite.Number); len(got) != 1 || got[0] != pr.Number {
		t.Errorf("cross-repository closures = %v, want one naming pull request %d", got, pr.Number)
	}
	if got := closedEvents(mainRepo.ID, alreadyClosed.Number); len(got) != 1 || got[0] != 0 {
		t.Errorf("already-closed issue closures = %v, want only the manual close", got)
	}
	if got := closedEvents(readRepo.ID, crossRead.Number); len(got) != 0 {
		t.Errorf("read-only cross-repository closures = %v, want none", got)
	}
	links = listed(owner)
	if entry := links[fmt.Sprintf("%s#%d", mainRepo.ID, keyword.Number)]; entry.ClosedAt == nil {
		t.Error("keyword link does not record that this merge closed it")
	}
	if entry := links[fmt.Sprintf("%s#%d", readRepo.ID, crossRead.Number)]; entry.ClosedAt != nil {
		t.Error("read-only cross-repository link claims a closure")
	}
	if entry := links[fmt.Sprintf("%s#%d", mainRepo.ID, alreadyClosed.Number)]; entry.ClosedAt != nil {
		t.Error("already-closed issue's link claims this merge closed it")
	}

	// Both timelines carry the relationship: the issue names the pull
	// request and the closure attribution, the pull request names the
	// issue, and a reader without the cross-repository grant sees
	// neither cross-repository entry.
	issueTimeline, err := issueService.Timeline(ctx, issues.TimelineInput{GetInput: issues.GetInput{
		Actor: owner, RepositoryID: mainRepo.ID, Number: keyword.Number,
	}})
	if err != nil {
		t.Fatal(err)
	}
	var sawLinked, sawAttribution bool
	for _, event := range issueTimeline.Events {
		if event.Action == issues.Linked && event.Number == pr.Number {
			sawLinked = true
		}
		if event.Action == audit.ActionIssueClosed && event.ClosedByPullRequestNumber == pr.Number &&
			event.ClosedByPullRequestRepository == "main-repo" {
			sawAttribution = true
		}
	}
	if !sawLinked || !sawAttribution {
		t.Errorf("issue timeline linked=%v attribution=%v: %+v", sawLinked, sawAttribution, issueTimeline.Events)
	}
	prTimeline, err := lifecycle.Timeline(ctx, GetInput{
		Actor: reader, RepositoryID: mainRepo.ID, Number: pr.Number,
	})
	if err != nil {
		t.Fatal(err)
	}
	var sawKeywordLink, sawPlainReference bool
	for _, event := range prTimeline {
		if event.Repository == "write-repo" || event.Repository == "read-repo" {
			t.Errorf("reader timeline leaked a private linked issue: %+v", event)
		}
		if event.Action == TimelineActionLinked && event.Number == keyword.Number {
			sawKeywordLink = true
		}
		if event.Action == TimelineActionReferenced && event.Number == plain.Number {
			sawPlainReference = true
		}
	}
	if !sawKeywordLink || !sawPlainReference {
		t.Errorf("pull-request timeline linked=%v referenced=%v: %+v", sawKeywordLink, sawPlainReference, prTimeline)
	}

	// Exactly once: reopening the issue and repeating or reconciling
	// the merge does not close it again.
	if _, err := issueService.Reopen(ctx, issues.ReopenInput{
		Actor: owner, RepositoryID: mainRepo.ID, Number: keyword.Number,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mergeService.Merge(ctx, mergeTestInput(owner, mainRepo.ID, pr.Number)); !errors.Is(err, ErrAlreadyMerged) {
		t.Fatalf("duplicate merge = %v, want %v", err, ErrAlreadyMerged)
	}
	if _, err := mergeService.ReconcileMerge(ctx, GetInput{
		Actor: owner, RepositoryID: mainRepo.ID, Number: pr.Number,
	}); err != nil {
		t.Fatal(err)
	}
	if got := state(mainRepo.ID, keyword.Number); got != "open" {
		t.Fatalf("duplicate/reconciled merge re-closed the issue: state = %s", got)
	}
	if got := closedEvents(mainRepo.ID, keyword.Number); len(got) != 1 {
		t.Fatalf("closures after duplicate merge = %v, want exactly one", got)
	}
}
