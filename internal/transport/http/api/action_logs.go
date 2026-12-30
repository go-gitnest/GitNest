package api

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions"
	"github.com/go-gitnest/GitNest/internal/permission"
	"github.com/go-gitnest/GitNest/internal/repository"
)

const actionLogTruncatedHeader = "X-GitNest-Log-Truncated"

// Authorized log content bypasses the JSON conditional response buffer.
// Errors still use the same writer and envelope as repository errors.
func actionLogWriter(w http.ResponseWriter) http.ResponseWriter {
	if buffered, ok := w.(*conditionalWriter); ok {
		copyHeaders(buffered.target.Header(), buffered.Header())
		buffered.logContent = true
		return buffered.target
	}
	return w
}

func RegisterActionLogs(mux *http.ServeMux, accounts AccountService, owners RepositoryOwnerLookup, repositories RepositoryService, logs *actions.LogService) {
	resolve := func(w http.ResponseWriter, r *http.Request) (repository.Principal, string, bool) {
		w.Header().Set("Cache-Control", "private, no-store")
		actor, ok := resourcePrincipal(w, r, accounts)
		if !ok {
			return actor, "", false
		}
		repo, _, _, ok := resolveRepositoryFor(w, r, owners, repositories, actor, repository.LevelRead, permission.Actions)
		return actor, repo.ID, ok
	}
	const prefix = "/api/v1/repos/{owner}/{repo}/actions/jobs/{job}/logs"
	mux.HandleFunc("GET "+prefix, func(w http.ResponseWriter, r *http.Request) {
		actor, repoID, ok := resolve(w, r)
		if !ok {
			return
		}
		log, err := logs.Open(r.Context(), actor, repoID, r.PathValue("job"))
		if err != nil {
			writeActionLogError(w, err)
			return
		}
		w = actionLogWriter(w)
		w.Header().Set(actionLogTruncatedHeader, strconv.FormatBool(log.Info().Truncated))
		actionLogText(w)
		http.ServeContent(w, r, "job.log", time.Time{}, log)
	})
	mux.HandleFunc("GET "+prefix+"/search", func(w http.ResponseWriter, r *http.Request) {
		actor, repoID, ok := resolve(w, r)
		if !ok {
			return
		}
		query := r.URL.Query()
		var step *int
		if query.Has("step") {
			n, err := strconv.ParseInt(query.Get("step"), 10, 32)
			if err != nil {
				n = -1
			}
			value := int(n)
			step = &value
		}
		result, err := logs.Search(r.Context(), actor, repoID, r.PathValue("job"), query.Get("q"), step)
		if err != nil {
			writeActionLogError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("GET "+prefix+"/stream", func(w http.ResponseWriter, r *http.Request) {
		actor, repoID, ok := resolve(w, r)
		if !ok {
			return
		}
		live, err := logs.OpenLive(r.Context(), actor, repoID, r.PathValue("job"))
		if err != nil {
			writeActionLogError(w, err)
			return
		}
		defer live.Close()
		streamActionLog(actionLogWriter(w), r, live)
	})
}

func actionLogText(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func streamActionLog(w http.ResponseWriter, r *http.Request, live *actions.LiveJobLog) {
	actionLogText(w)
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	control := http.NewResponseController(w)
	defer control.SetWriteDeadline(time.Time{})
	w.Header().Add("Trailer", actionLogTruncatedHeader)
	_ = control.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := control.Flush(); err != nil {
		return
	}
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	var offset int64
	for r.Context().Err() == nil {
		data, info, err := live.ReadNext(r.Context(), offset)
		if err != nil {
			return
		}
		_ = control.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if len(data) != 0 {
			n, err := w.Write(data)
			offset += int64(n)
			if err != nil || control.Flush() != nil {
				return
			}
		}
		if offset >= info.Size && info.State.Terminal() {
			w.Header().Set(actionLogTruncatedHeader, strconv.FormatBool(info.Truncated))
			return
		}
		if len(data) == 0 {
			// No backlog is queued while the connection is idle.
			_ = control.SetWriteDeadline(time.Time{})
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
			}
		}
	}
}

func writeActionLogError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, actions.ErrLogNotFound):
		writeAPINotFound(w)
	case errors.Is(err, actions.ErrLogNotStarted), errors.Is(err, actions.ErrLogNotCompleted):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, actions.ErrLogStreamLimit):
		writeError(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, actions.ErrLogSearchInvalid):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		writeDomainError(w, err)
	}
}
