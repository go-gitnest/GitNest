package actions

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-gitnest/GitNest/internal/actions/scheduler"
)

const (
	LogChunkBytes       = 32 << 10
	DefaultJobLogBytes  = 50 << 20
	LogTruncationMarker = "\n[GitNest: job log truncated]\n"
)

func logByteLimit(limit int64) int64 {
	if limit <= 0 {
		return DefaultJobLogBytes
	}
	return min(int64(DefaultJobLogBytes), max(limit, int64(len(LogTruncationMarker))))
}

func capLog(data []byte, size, limit int64, alreadyTruncated bool) ([]byte, bool) {
	if alreadyTruncated {
		return nil, true
	}
	// Reserve space for the marker throughout the job.
	remaining := max(0, limit-size-int64(len(LogTruncationMarker)))
	if int64(len(data)) <= remaining {
		return data, false
	}
	return append(append([]byte(nil), data[:remaining]...), LogTruncationMarker...), true
}

func logLabel(value string) string {
	value = strings.ToValidUTF8(strings.ReplaceAll(value, "\x00", ""), "�")
	if len(value) <= 512 {
		return value
	}
	end := 512
	for !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end]
}

type PostgresLogStore struct {
	db *sql.DB
}

func NewPostgresLogStore(db *sql.DB) *PostgresLogStore { return &PostgresLogStore{db: db} }

type leasedJobLog struct {
	db    *sql.DB
	job   scheduler.Job
	limit int64
}

func (s *PostgresLogStore) forLease(job scheduler.Job, limit int64) *leasedJobLog {
	return &leasedJobLog{db: s.db, job: job, limit: logByteLimit(limit)}
}

func (l *leasedJobLog) change(ctx context.Context, id string, operation func(*sql.Tx, int64, bool) error) error {
	if id != l.job.ID {
		return scheduler.ErrLeaseLost
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Serialize writes against scheduler completion or lease recovery. A
	// restarted or cancelled runner cannot append to the next attempt.
	var locked bool
	err = tx.QueryRowContext(ctx, `
		SELECT true FROM workflow_jobs
		WHERE id = $1 AND state = 'in_progress' AND runner_id = $2
		  AND attempt = $3 AND lease_expires_at > $4
		FOR UPDATE`, id, l.job.RunnerID, l.job.Attempt, time.Now().UTC()).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return scheduler.ErrLeaseLost
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO job_log_state (job_id) VALUES ($1) ON CONFLICT DO NOTHING`, id); err != nil {
		return err
	}
	var size int64
	var truncated bool
	if err := tx.QueryRowContext(ctx, `
		SELECT byte_count, truncated FROM job_log_state WHERE job_id = $1`, id).Scan(&size, &truncated); err != nil {
		return err
	}
	if err := operation(tx, size, truncated); err != nil {
		return err
	}
	return tx.Commit()
}

func (l *leasedJobLog) BeginStep(ctx context.Context, id string, step int, stepID, name string) error {
	return l.change(ctx, id, func(tx *sql.Tx, size int64, _ bool) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE job_log_steps SET end_offset = $3, conclusion = 'interrupted'
			WHERE job_id = $1 AND attempt < $2 AND end_offset IS NULL`, id, l.job.Attempt, size); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO job_log_steps (job_id, attempt, step_index, step_id, step_name, start_offset)
			VALUES ($1, $2, $3, $4, $5, $6)`, id, l.job.Attempt, step, logLabel(stepID), logLabel(name), size)
		return err
	})
}

func (l *leasedJobLog) EndStep(ctx context.Context, id string, step int, conclusion string) error {
	return l.change(ctx, id, func(tx *sql.Tx, size int64, _ bool) error {
		result, err := tx.ExecContext(ctx, `
			UPDATE job_log_steps SET end_offset = $4, conclusion = $5
			WHERE job_id = $1 AND attempt = $2 AND step_index = $3 AND end_offset IS NULL`, id, l.job.Attempt, step, size, conclusion)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return errors.New("Actions log step is not open")
		}
		return nil
	})
}

func (l *leasedJobLog) interruptOpenStep(ctx context.Context) error {
	return l.change(ctx, l.job.ID, func(tx *sql.Tx, size int64, _ bool) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE job_log_steps SET end_offset = $3, conclusion = 'interrupted'
			WHERE job_id = $1 AND attempt = $2 AND end_offset IS NULL`, l.job.ID, l.job.Attempt, size)
		return err
	})
}

// Write accepts already-masked bytes from the runner.
func (l *leasedJobLog) Write(ctx context.Context, id string, step int, p []byte) error {
	if len(p) == 0 {
		return nil
	}
	if len(p) > LogChunkBytes {
		return errors.New("Actions log input exceeds the chunk limit")
	}
	return l.change(ctx, id, func(tx *sql.Tx, size int64, truncated bool) error {
		if truncated {
			return nil
		}
		var start int64
		if err := tx.QueryRowContext(ctx, `
			SELECT start_offset FROM job_log_steps
			WHERE job_id = $1 AND attempt = $2 AND step_index = $3 AND end_offset IS NULL`, id, l.job.Attempt, step).Scan(&start); err != nil {
			return err
		}
		data, truncated := capLog(p, size, l.limit, false)
		originalSize := size
		var tailOffset int64
		var tailLength int
		err := tx.QueryRowContext(ctx, `
			SELECT byte_offset, octet_length(data) FROM job_logs
			WHERE job_id = $1 AND byte_offset >= $2 AND byte_offset < $3
			ORDER BY byte_offset DESC LIMIT 1`, id, start, size).Scan(&tailOffset, &tailLength)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && tailLength < LogChunkBytes {
			n := min(len(data), LogChunkBytes-tailLength)
			if _, err := tx.ExecContext(ctx, `
				UPDATE job_logs SET data = data || $3 WHERE job_id = $1 AND byte_offset = $2`, id, tailOffset, data[:n]); err != nil {
				return err
			}
			data, size = data[n:], size+int64(n)
		}
		for chunk := range slices.Chunk(data, LogChunkBytes) {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO job_logs (job_id, attempt, step_index, byte_offset, data)
				VALUES ($1, $2, $3, $4, $5)`, id, l.job.Attempt, step, size, chunk); err != nil {
				return err
			}
			size += int64(len(chunk))
		}
		if size == originalSize {
			return nil
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE job_log_state SET byte_count = $2, truncated = $3 WHERE job_id = $1`, id, size, truncated)
		return err
	})
}
