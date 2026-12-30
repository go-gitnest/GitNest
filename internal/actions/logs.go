package actions

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"sync"

	"github.com/go-gitnest/GitNest/internal/actions/scheduler"
	"github.com/go-gitnest/GitNest/internal/permission"
	"github.com/go-gitnest/GitNest/internal/repository"
	"github.com/google/uuid"
)

var (
	ErrLogNotFound      = errors.New("Actions job log was not found")
	ErrLogNotCompleted  = errors.New("Actions job has not completed")
	ErrLogNotStarted    = errors.New("Actions job has not started")
	ErrLogStreamLimit   = errors.New("too many live readers for this Actions job")
	ErrLogSearchInvalid = errors.New("Actions log search requires a query of 1 to 1024 bytes and a valid step index")
)

const maxJobLogStreams = 8

type JobLogInfo struct {
	JobID      string          `json:"job_id"`
	Size       int64           `json:"size"`
	Truncated  bool            `json:"truncated"`
	State      scheduler.State `json:"state"`
	Conclusion string          `json:"conclusion"`
}

type StepLogBoundary struct {
	Index      int    `json:"index"`
	Attempt    int    `json:"attempt"`
	ID         string `json:"id"`
	Name       string `json:"name"`
	Start      int64  `json:"start"`
	End        int64  `json:"end"`
	Conclusion string `json:"conclusion"`
}

type JobLogSearch struct {
	JobLogInfo
	Steps []StepLogBoundary `json:"steps"`
}

type LogService struct {
	store        *PostgresLogStore
	repositories repository.ResourceAccess
	mu           sync.Mutex
	streams      map[string]int
}

func NewLogService(store *PostgresLogStore, repositories repository.ResourceAccess) *LogService {
	return &LogService{store: store, repositories: repositories, streams: make(map[string]int)}
}

func (s *LogService) Info(ctx context.Context, actor repository.Principal, repoID, jobID string) (JobLogInfo, error) {
	job, err := uuid.Parse(jobID)
	if err != nil {
		return JobLogInfo{}, ErrLogNotFound
	}
	if _, _, err := s.repositories.RequireResource(ctx, actor, repoID, permission.Actions, repository.LevelRead, repository.LevelRead); err != nil {
		if errors.Is(err, repository.ErrNotFound) || errors.Is(err, repository.ErrForbidden) {
			return JobLogInfo{}, ErrLogNotFound
		}
		return JobLogInfo{}, err
	}
	info := JobLogInfo{JobID: job.String()}
	err = s.store.db.QueryRowContext(ctx, `
		SELECT j.state, j.execution_conclusion, COALESCE(l.byte_count, 0), COALESCE(l.truncated, false)
		FROM workflow_jobs j JOIN workflow_runs r ON r.id = j.run_id
		LEFT JOIN job_log_state l ON l.job_id = j.id
		WHERE j.id = $1 AND r.repository_id = $2`, info.JobID, repoID).
		Scan(&info.State, &info.Conclusion, &info.Size, &info.Truncated)
	if errors.Is(err, sql.ErrNoRows) {
		return JobLogInfo{}, ErrLogNotFound
	}
	return info, err
}

func (s *LogService) Open(ctx context.Context, actor repository.Principal, repoID, jobID string) (*JobLogReader, error) {
	info, err := s.Info(ctx, actor, repoID, jobID)
	if err != nil {
		return nil, err
	}
	if !info.State.Terminal() {
		return nil, ErrLogNotCompleted
	}
	return &JobLogReader{ctx: ctx, store: s.store, info: info}, nil
}

// JobLogReader reads a bounded snapshot. It loads only the chunk needed at the
// requested byte offset, including when serving an HTTP range request.
type JobLogReader struct {
	ctx    context.Context
	store  *PostgresLogStore
	info   JobLogInfo
	offset int64
	start  int64
	data   []byte
}

func (r *JobLogReader) Info() JobLogInfo { return r.info }

func (r *JobLogReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.offset >= r.info.Size {
		return 0, io.EOF
	}
	if r.offset < r.start || r.offset >= r.start+int64(len(r.data)) {
		start, data, err := r.store.chunkAt(r.ctx, r.info.JobID, r.offset)
		if err != nil {
			return 0, err
		}
		r.start, r.data = start, data
	}
	n := copy(p[:min(int64(len(p)), r.info.Size-r.offset)], r.data[r.offset-r.start:])
	r.offset += int64(n)
	return n, nil
}

func (r *JobLogReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += r.offset
	case io.SeekEnd:
		offset += r.info.Size
	default:
		return 0, errors.New("invalid log seek origin")
	}
	if offset < 0 {
		return 0, errors.New("invalid log offset")
	}
	r.offset = offset
	return offset, nil
}

func (s *PostgresLogStore) chunkAt(ctx context.Context, jobID string, offset int64) (int64, []byte, error) {
	var start int64
	var data []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT byte_offset, data FROM job_logs
		WHERE job_id = $1 AND byte_offset <= $2 ORDER BY byte_offset DESC LIMIT 1`, jobID, offset).
		Scan(&start, &data)
	if err == nil && offset >= start+int64(len(data)) {
		err = io.ErrUnexpectedEOF
	}
	return start, data, err
}

// LiveJobLog is a pull-based stream with no producer queue. A slow reader
// keeps one chunk in memory and never delays log writes.
type LiveJobLog struct {
	service *LogService
	actor   repository.Principal
	repoID  string
	jobID   string
	close   sync.Once
}

func (s *LogService) OpenLive(ctx context.Context, actor repository.Principal, repoID, jobID string) (*LiveJobLog, error) {
	info, err := s.Info(ctx, actor, repoID, jobID)
	if err != nil {
		return nil, err
	}
	if info.State == scheduler.StateQueued && info.Size == 0 {
		return nil, ErrLogNotStarted
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.streams[info.JobID] >= maxJobLogStreams {
		return nil, ErrLogStreamLimit
	}
	s.streams[info.JobID]++
	return &LiveJobLog{service: s, actor: actor, repoID: repoID, jobID: info.JobID}, nil
}

func (l *LiveJobLog) Close() {
	l.close.Do(func() {
		s := l.service
		s.mu.Lock()
		defer s.mu.Unlock()
		s.streams[l.jobID]--
		if s.streams[l.jobID] == 0 {
			delete(s.streams, l.jobID)
		}
	})
}

func (l *LiveJobLog) ReadNext(ctx context.Context, offset int64) ([]byte, JobLogInfo, error) {
	info, err := l.service.Info(ctx, l.actor, l.repoID, l.jobID)
	if err != nil || offset >= info.Size {
		return nil, info, err
	}
	if offset < 0 {
		return nil, info, errors.New("invalid Actions log offset")
	}
	start, data, err := l.service.store.chunkAt(ctx, info.JobID, offset)
	if err != nil {
		return nil, info, err
	}
	return data[offset-start : min(int64(len(data)), info.Size-start)], info, nil
}

func (s *LogService) Search(ctx context.Context, actor repository.Principal, repoID, jobID, query string, step *int) (JobLogSearch, error) {
	info, err := s.Info(ctx, actor, repoID, jobID)
	if err != nil {
		return JobLogSearch{}, err
	}
	if len(query) == 0 || len(query) > 1024 || (step != nil && *step < 0) {
		return JobLogSearch{}, ErrLogSearchInvalid
	}
	rows, err := s.store.db.QueryContext(ctx, `
		SELECT attempt, step_index, step_id, step_name, start_offset,
		       LEAST(COALESCE(end_offset, $2), $2), conclusion
		FROM job_log_steps WHERE job_id = $1 AND start_offset < $2
		  AND ($3::integer IS NULL OR step_index = $3)
		ORDER BY attempt, step_index`, info.JobID, info.Size, step)
	if err != nil {
		return JobLogSearch{}, err
	}
	defer rows.Close()
	var steps []StepLogBoundary
	for rows.Next() {
		var step StepLogBoundary
		if err := rows.Scan(&step.Attempt, &step.Index, &step.ID, &step.Name, &step.Start, &step.End, &step.Conclusion); err != nil {
			return JobLogSearch{}, err
		}
		steps = append(steps, step)
	}
	if err := rows.Err(); err != nil {
		return JobLogSearch{}, err
	}
	rows.Close()
	result := JobLogSearch{JobLogInfo: info, Steps: make([]StepLogBoundary, 0)}
	for _, step := range steps {
		found, err := s.store.searchStep(ctx, info.JobID, step, []byte(query))
		if err != nil {
			return JobLogSearch{}, err
		}
		if found {
			result.Steps = append(result.Steps, step)
		}
	}
	return result, nil
}

func (s *PostgresLogStore) searchStep(ctx context.Context, jobID string, step StepLogBoundary, query []byte) (bool, error) {
	var overlap []byte
	for offset := step.Start; offset < step.End; {
		start, data, err := s.chunkAt(ctx, jobID, offset)
		if err != nil {
			return false, err
		}
		data = data[offset-start : min(int64(len(data)), step.End-start)]
		window := append(overlap, data...)
		if bytes.Contains(window, query) {
			return true, nil
		}
		overlap = window[len(window)-min(len(window), len(query)-1):]
		offset += int64(len(data))
	}
	return false, nil
}
