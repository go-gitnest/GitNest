package issues

import (
	"context"
	"database/sql"

	"github.com/go-gitnest/GitNest/internal/assignees"
	"github.com/go-gitnest/GitNest/internal/notifications"
)

// AssignAssignee applies one assignment and its record in one transaction,
// and notifies the assignee in the same transaction when notifications are
// wired. Eligibility is decided by `internal/assignees` inside the
// transaction, against the explicit grants as they stand then.
func (s *PostgresStore) AssignAssignee(ctx context.Context, input StoreAssign) (Assignee, bool, error) {
	var assignee Assignee
	var inserted bool
	var eventID string
	err := s.change(ctx, input.Event, func(tx *sql.Tx) error {
		var err error
		assignee, inserted, eventID, err = assignees.AssignTx(ctx, tx, assignees.AssignInput{
			IssueID: input.IssueID, RepositoryID: input.RepositoryID,
			UserID: input.UserID, Event: input.Event,
		})
		if err != nil || !inserted || s.notifications == nil {
			return err
		}
		return s.notifications.FanOut(ctx, tx, notifications.Event{
			ID: eventID, IssueID: input.IssueID, ActorID: input.Event.ActorID,
			Action: notifications.IssueAssigned, AssigneeIDs: []string{input.UserID},
		})
	})
	if err != nil {
		return Assignee{}, false, err
	}
	return assignee, inserted, nil
}

// UnassignAssignee removes one assignment with its record. No notification
// is sent: being unassigned is visible on the timeline, and an inbox entry
// for work that is no longer yours is noise.
func (s *PostgresStore) UnassignAssignee(ctx context.Context, input StoreAssign) error {
	return s.change(ctx, input.Event, func(tx *sql.Tx) error {
		return assignees.UnassignTx(ctx, tx, assignees.UnassignInput{
			IssueID: input.IssueID, RepositoryID: input.RepositoryID,
			UserID: input.UserID, Event: input.Event,
		})
	})
}

// ListAssignees returns an issue's assignees.
func (s *PostgresStore) ListAssignees(ctx context.Context, issueID string) ([]Assignee, error) {
	return assignees.List(ctx, s.db, issueID)
}
