package api

import (
	"context"
	"net/http"

	"github.com/go-gitnest/GitNest/internal/reactions"
	"github.com/go-gitnest/GitNest/internal/repository"
)

type ReactionService interface {
	Toggle(context.Context, reactions.ToggleInput) ([]reactions.Reaction, error)
	List(context.Context, repository.Principal, reactions.Target) ([]reactions.Reaction, error)
}
type reactionResponse struct {
	Emoji   string `json:"emoji"`
	Count   int    `json:"count"`
	Reacted bool   `json:"reacted"`
}

// RegisterReactions exposes the issue and nested comment reaction resources.
func RegisterReactions(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup, repositories RepositoryService, service ReactionService, issueService IssueService, commentService CommentService) {
	handle := func(w http.ResponseWriter, r *http.Request) {
		var target reactions.Target
		var actor repository.Principal
		if r.PathValue("comment") != "" {
			row, principal, issue, comment, ok := resolveOneComment(w, r, accounts, owners, repositories, commentService, issueService)
			if !ok {
				return
			}
			actor = principal
			target = reactions.Target{RepositoryID: row.ID, IssueID: issue.ID, CommentID: comment.ID, Kind: reactions.TargetComment}
		} else {
			row, principal, issue, ok := resolveCommentIssue(w, r, accounts, owners, repositories, issueService)
			if !ok {
				return
			}
			actor = principal
			target = reactions.Target{RepositoryID: row.ID, IssueID: issue.ID, Kind: reactions.TargetIssue}
		}
		var found []reactions.Reaction
		var err error
		if r.Method == http.MethodPost {
			var body struct {
				Emoji string `json:"emoji"`
			}
			if !decodeJSONBody(w, r, &body) {
				return
			}
			found, err = service.Toggle(r.Context(), reactions.ToggleInput{Actor: actor, Target: target, Emoji: body.Emoji})
		} else {
			found, err = service.List(r.Context(), actor, target)
		}
		if err != nil {
			writeDomainError(w, err)
			return
		}
		out := make([]reactionResponse, 0, len(found))
		for _, row := range found {
			out = append(out, reactionResponse{row.Emoji, row.Count, row.Reacted})
		}
		writeAPIJSON(w, http.StatusOK, false, out)
	}
	for _, method := range []string{"GET", "POST"} {
		mux.HandleFunc(method+" /api/v1/repos/{owner}/{repo}/issues/{number}/reactions", handle)
		mux.HandleFunc(method+" /api/v1/repos/{owner}/{repo}/issues/{number}/comments/{comment}/reactions", handle)
	}
}
