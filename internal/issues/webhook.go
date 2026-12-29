package issues

import (
	"context"
	"database/sql"
	"strconv"

	"github.com/go-gitnest/GitNest/internal/webhooks/event"
)

func webhookIssue(issue Issue) event.Issue {
	author := issue.AuthorID
	if author == "" {
		author = issue.AuthorAppID
	}
	return event.Issue{ID: issue.ID, Number: issue.Number, Title: issue.Title, Body: issue.Body, State: string(issue.State),
		User: event.Account{ID: author, Login: issue.AuthorName}, CreatedAt: issue.CreatedAt.UTC(), UpdatedAt: issue.UpdatedAt.UTC()}
}

// ReadWebhookIssue supplies the issue snapshot for a related transaction,
// including comments and pull-request merges that close an issue.
func ReadWebhookIssue(ctx context.Context, tx *sql.Tx, id string) (Issue, error) {
	return readIssue(ctx, tx, `WHERE issues.id = $1`, id)
}

func WebhookPayload(issue Issue) event.Issue { return webhookIssue(issue) }

func EnqueueWebhook(ctx context.Context, tx *sql.Tx, issue Issue, action, actorID, appID string) error {
	return event.Enqueue(ctx, tx, event.Occurrence{Name: event.EventIssue, Action: action,
		Key: issue.ID + ":" + strconv.Itoa(issue.Version) + ":" + action, RepositoryID: issue.RepositoryID,
		SenderID: actorID, SenderAppID: appID}, event.IssuePayload{Issue: webhookIssue(issue)})
}
