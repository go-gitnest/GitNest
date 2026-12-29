package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-gitnest/GitNest/internal/actions"
	"github.com/go-gitnest/GitNest/internal/actions/workflow"
	"github.com/go-gitnest/GitNest/internal/repository"
)

// RegisterActions mounts the two dispatch surfaces.  Authorization is still
// resolved by the repository service in resolveRepository, and the Actions
// service performs workflow and input validation after that decision.
func RegisterActions(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup, repositories RepositoryService, service *actions.Service) {
	if service == nil {
		return
	}
	mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches", func(w http.ResponseWriter, r *http.Request) {
		row, user, _, ok := resolveRepository(w, r, accounts, owners, repositories, repository.LevelWrite)
		if !ok {
			return
		}
		var body struct {
			Ref    string         `json:"ref"`
			Inputs map[string]any `json:"inputs"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		stored, err := service.FindWorkflowByID(r.Context(), row.ID, r.PathValue("workflow_id"))
		if err != nil {
			if errors.Is(err, actions.ErrWorkflowNotFound) {
				writeAPINotFound(w)
				return
			}
			writeDomainError(w, err)
			return
		}
		if body.Ref == "" {
			body.Ref = row.DefaultBranch
		}
		requests, err := service.Dispatch(r.Context(), row.ID, stored.Definition, body.Ref, user.ID, body.Inputs)
		if err != nil {
			writeActionsError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, struct {
			RunID     string `json:"run_id"`
			RequestID string `json:"request_id"`
		}{RunID: requests[0].RunID, RequestID: requests[0].ID})
	})

	mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/dispatches", func(w http.ResponseWriter, r *http.Request) {
		row, user, _, ok := resolveRepository(w, r, accounts, owners, repositories, repository.LevelWrite)
		if !ok {
			return
		}
		var body struct {
			EventType     string         `json:"event_type"`
			ClientPayload map[string]any `json:"client_payload"`
		}
		if !decodeJSONWithLimit(w, r, &body, actions.WorkflowDispatchBodyLimit) {
			return
		}
		payload, err := json.Marshal(body.ClientPayload)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "the client payload could not be encoded")
			return
		}
		if body.ClientPayload == nil {
			payload = []byte("{}")
		}
		requests, err := service.IngestStored(r.Context(), row.ID, actions.Event{
			Name: actions.EventRepositoryDispatch, ID: r.Header.Get("X-GitHub-Delivery"), RepositoryID: row.ID,
			ActorID: user.ID, EventType: body.EventType, Payload: payload,
		})
		if err != nil {
			writeActionsError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, struct {
			Count int `json:"run_count"`
		}{Count: len(requests)})
	})
}

func writeActionsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, actions.ErrWorkflowNotFound):
		writeAPINotFound(w)
	case errors.Is(err, workflow.ErrUnknownInput), errors.Is(err, workflow.ErrInvalidInput),
		errors.Is(err, workflow.ErrMissingInput), errors.Is(err, workflow.ErrInvalidPayload),
		errors.Is(err, workflow.ErrPayloadTooLarge), errors.Is(err, workflow.ErrInvalidWorkflow),
		errors.Is(err, actions.ErrInvalidEvent), errors.Is(err, actions.ErrNoMatchingWorkflow):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		writeDomainError(w, err)
	}
}
