package web

import (
	"context"
	"net/http"
	"strconv"

	"github.com/go-gitnest/GitNest/internal/comments"
	"github.com/go-gitnest/GitNest/internal/issues"
	"github.com/go-gitnest/GitNest/internal/reactions"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/go-gitnest/GitNest/internal/tasks"
)

type ReactionService interface {
	List(context.Context, repository.Principal, reactions.Target) ([]reactions.Reaction, error)
	Toggle(context.Context, reactions.ToggleInput) ([]reactions.Reaction, error)
}

func (h *Handler) WithReactions(service ReactionService) *Handler {
	h.reactions = service
	return h
}

type bodyControls struct {
	Action, CSRF     string
	Comment, Version int
	Progress         tasks.Progress
	TaskNumbers      []int
	Reactions        []reactions.Reaction
}

func (h *Handler) bodyControls(c requestContext, view *resolved, issue issues.Issue, comment comments.Comment, csrf string, edit bool) bodyControls {
	out := bodyControls{Action: h.issueHref(view, issue.Number), CSRF: csrf, Comment: comment.Number, Version: issue.Version}
	body := issue.Body
	target := reactions.Target{Kind: reactions.TargetIssue, RepositoryID: view.row.ID, IssueID: issue.ID}
	if comment.Number > 0 {
		body, out.Version = comment.Body, comment.Version
		target.Kind, target.CommentID = reactions.TargetComment, comment.ID
	}
	out.Progress = tasks.Parse(body)
	if csrf != "" && edit {
		for i := range out.Progress.Total {
			out.TaskNumbers = append(out.TaskNumbers, i+1)
		}
	}
	if h.reactions != nil {
		found, err := h.reactions.List(c.request.Context(), c.viewer(), target)
		if err != nil {
			return out
		}
		if csrf == "" {
			out.Reactions = found
		} else {
			for _, name := range reactions.Emojis() {
				r := reactions.Reaction{Emoji: name}
				for _, current := range found {
					if current.Emoji == name {
						r = current
						break
					}
				}
				out.Reactions = append(out.Reactions, r)
			}
		}
	}
	return out
}

func (h *Handler) applyBodyAction(c requestContext, view *resolved, n int64, v formValues) {
	ctx, actor := c.request.Context(), c.viewer()
	issue, err := h.issues.Get(ctx, issues.GetInput{Actor: actor, RepositoryID: view.row.ID, Number: n})
	if err != nil {
		c.notFound()
		return
	}
	target := reactions.Target{Kind: reactions.TargetIssue, RepositoryID: view.row.ID, IssueID: issue.ID}
	if raw := c.request.PostFormValue("comment_number"); raw != "" {
		number, err := strconv.Atoi(raw)
		if err != nil || number < 1 || h.comments == nil {
			c.notFound()
			return
		}
		comment, err := h.comments.GetByNumber(ctx, comments.GetByNumberInput{Actor: actor, RepositoryID: view.row.ID, IssueID: issue.ID, Number: number})
		if err != nil {
			c.notFound()
			return
		}
		target.Kind, target.CommentID = reactions.TargetComment, comment.ID
	}
	if v.action == "reaction" {
		if h.reactions == nil {
			c.notFound()
			return
		}
		_, err = h.reactions.Toggle(ctx, reactions.ToggleInput{Actor: actor, Target: target, Emoji: c.request.PostFormValue("emoji")})
	} else {
		index, parseErr := strconv.Atoi(c.request.PostFormValue("task"))
		switch {
		case parseErr != nil || index < 0:
			err = tasks.ErrInvalidTask
		case target.Kind == reactions.TargetComment:
			_, err = h.comments.Edit(ctx, comments.EditInput{Actor: actor, RepositoryID: view.row.ID, IssueID: issue.ID, CommentID: target.CommentID, ToggleTask: &index, ExpectedVersion: v.version})
		default:
			_, err = h.issues.Edit(ctx, issues.EditInput{Actor: actor, RepositoryID: view.row.ID, Number: n, ToggleTask: &index, ExpectedVersion: v.version})
		}
	}
	if err != nil {
		h.renderUpdateError(c, view, n, err, v)
		return
	}
	h.redirectToIssue(c, view, n)
}

func (h *Handler) applyTransfer(c requestContext, view *resolved, n int64, v formValues) {
	ctx, actor := c.request.Context(), c.viewer()
	id, err := issues.DestinationID(ctx, actor, c.request.PostFormValue("destination"), h.owners, h.repositories)
	if err != nil {
		h.renderUpdateError(c, view, n, err, v)
		return
	}
	moved, err := h.issues.Transfer(ctx, issues.TransferInput{
		Actor: actor, RepositoryID: view.row.ID, Number: n, DestinationRepositoryID: id, Request: formRequestContext(c.request),
	})
	if err != nil {
		h.renderUpdateError(c, view, n, err, v)
		return
	}
	http.Redirect(c.writer, c.request, h.basePath+moved.Path()+"?outcome=moved", http.StatusSeeOther)
}
