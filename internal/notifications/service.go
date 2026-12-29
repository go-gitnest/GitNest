// Package notifications owns issue thread subscriptions and the personal inbox.
package notifications

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/go-gitnest/GitNest/internal/repository"
)

var (
	ErrNotFound       = errors.New("notification thread not found")
	ErrSignInRequired = errors.New("sign in to access notifications")
	ErrInvalidChange  = errors.New("supply a subscription mode of participating, all, or ignore, or change mute")
)

type Reason string

const (
	ReasonAuthor Reason = "author"
	// ReasonAssigned is produced by issue assignment (W2.5b): a newly assigned
	// account, and current assignees as thread participants.
	ReasonAssigned Reason = "assigned"
	// ReasonReviewRequested is a schema/API value only until review requests
	// land in phase 3.
	ReasonMentioned       Reason = "mentioned"
	ReasonCommented       Reason = "commented"
	ReasonSubscribed      Reason = "subscribed"
	ReasonReviewRequested Reason = "review-requested"
)

type Mode string

const (
	ModeParticipating Mode = "participating"
	ModeAll           Mode = "all"
	ModeIgnore        Mode = "ignore"
)

type Subscription struct {
	Mode  Mode `json:"mode"`
	Muted bool `json:"muted"`
}

// Change updates either preference independently.
type Change struct {
	Mode  *Mode `json:"mode"`
	Muted *bool `json:"muted"`
}

// Target addresses a thread by public ID or by its issue's repository and number.
type Target struct {
	ThreadID     string
	RepositoryID string
	Number       int64
}

type Notification struct {
	Action    string     `json:"action"`
	Reason    Reason     `json:"reason"`
	CreatedAt time.Time  `json:"created_at"`
	ReadAt    *time.Time `json:"read_at"`
}

type Thread struct {
	ID           string       `json:"id"`
	Owner        string       `json:"owner"`
	Repository   string       `json:"repository"`
	Number       int64        `json:"number"`
	Title        string       `json:"title"`
	Latest       Notification `json:"latest"`
	Unread       int64        `json:"unread_count"`
	Total        int64        `json:"notification_count"`
	Subscription Subscription `json:"subscription"`
}

type Page struct {
	Threads []Thread
	HasMore bool
}

type ThreadPage struct {
	Thread
	Events  []Notification `json:"notifications"`
	HasMore bool           `json:"-"`
}

type RepositoryAccess interface {
	Require(context.Context, repository.Principal, string, repository.Level) (repository.Repository, repository.Level, error)
}

type Service struct {
	db     *sql.DB
	access func(*sql.Tx) RepositoryAccess
}

// NewService uses the shared repository permission policy on the same
// transaction as the notification query or write.
func NewService(db *sql.DB, access func(*sql.Tx) RepositoryAccess) *Service {
	return &Service{db: db, access: access}
}

func (s *Service) readTransaction(ctx context.Context) (*sql.Tx, error) {
	return s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}

func pageSize(limit int) int {
	if limit < 1 {
		return 30
	}
	return min(limit, 100)
}
