package comments

import (
	"context"
	"database/sql"
	"strconv"

	"github.com/go-gitnest/GitNest/internal/issues"
	"github.com/go-gitnest/GitNest/internal/webhooks/event"
)

func enqueueCommentWebhook(ctx context.Context, tx *sql.Tx, comment Comment, action, actorID string) error {
	issue, err := issues.ReadWebhookIssue(ctx, tx, comment.IssueID)
	if err != nil {
		return err
	}
	updated := comment.CreatedAt
	if comment.EditedAt != nil {
		updated = *comment.EditedAt
	}
	return event.Enqueue(ctx, tx, event.Occurrence{Name: event.EventIssueComment, Action: action,
		Key: comment.ID + ":" + strconv.Itoa(comment.Version), RepositoryID: issue.RepositoryID, SenderID: actorID},
		event.IssueCommentPayload{Issue: issues.WebhookPayload(issue), Comment: event.Comment{ID: comment.ID,
			Body: comment.Body, User: event.Account{ID: comment.AuthorID, Login: comment.AuthorName},
			CreatedAt: comment.CreatedAt.UTC(), UpdatedAt: updated.UTC()}})
}
