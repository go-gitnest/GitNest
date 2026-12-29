package api

import (
	"net/http"
	"strconv"

	"github.com/go-gitnest/GitNest/internal/pullrequest"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// RegisterCheckRuns mounts the ingestion route reserved for Actions.
func RegisterCheckRuns(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup, repositories RepositoryService, service pullrequest.CheckRunService) {
	mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/pulls/{number}/check-runs", func(w http.ResponseWriter, r *http.Request) {
		// The repository resolves before the session is demanded, so an
		// anonymous caller on a private repository receives the same
		// not-found as every other pull-request endpoint rather than a
		// 401 that confirms the repository exists.
		row, _, _, ok := resolveRepository(w, r, accounts, owners, repositories, repository.LevelNone)
		if !ok {
			return
		}
		user, digest, ok := requireSession(w, r, accounts)
		if !ok || !requireCSRF(w, r, digest) {
			return
		}
		number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
		if err != nil || number < 1 {
			writeAPINotFound(w)
			return
		}
		var body struct {
			Name       string                      `json:"name"`
			HeadOID    string                      `json:"head_oid"`
			Status     pullrequest.CheckStatus     `json:"status"`
			Conclusion pullrequest.CheckConclusion `json:"conclusion"`
			DetailsURL string                      `json:"details_url"`
			Required   bool                        `json:"required"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		if _, err := service.SubmitCheckRun(r.Context(), pullrequest.SubmitCheckRunInput{
			Actor: principalFor(user), RepositoryID: row.ID, Number: number, Name: body.Name,
			HeadOID: body.HeadOID, Status: body.Status, Conclusion: body.Conclusion,
			DetailsURL: body.DetailsURL, Required: body.Required, Request: requestContextFor(r),
		}); err != nil {
			writeDomainError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	})
}
