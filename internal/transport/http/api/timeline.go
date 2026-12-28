package api

import (
	"github.com/go-gitnest/GitNest/internal/audit"
	"github.com/go-gitnest/GitNest/internal/issues"
)

type timelineIssue struct {
	Repository string `json:"repository"`
	Number     int64  `json:"number"`
}

type timelineResponse struct {
	Event         string         `json:"event"`
	CreatedAt     string         `json:"created_at"`
	Actor         *issueUser     `json:"actor,omitempty"`
	Source        *timelineIssue `json:"source,omitempty"`
	Target        *timelineIssue `json:"target,omitempty"`
	CommentNumber int            `json:"comment_number,omitempty"`
}

func newTimelineResponse(event issues.TimelineEvent) timelineResponse {
	item := timelineResponse{
		Event: event.Action, CreatedAt: formatIssueTime(event.CreatedAt),
		CommentNumber: event.CommentNumber,
	}
	if event.ActorName != "" {
		item.Actor = &issueUser{Login: event.ActorName}
	}
	switch event.Action {
	case audit.ActionIssueCreated:
		item.Event = "opened"
	case audit.ActionIssueClosed:
		item.Event = "closed"
	case audit.ActionIssueReopened:
		item.Event = "reopened"
	case issues.Referenced, issues.CrossReferenced:
		link := &timelineIssue{Repository: event.Owner + "/" + event.Repository, Number: event.Number}
		if event.Action == issues.Referenced {
			item.Target = link
		} else {
			item.Source = link
		}
	}
	return item
}
