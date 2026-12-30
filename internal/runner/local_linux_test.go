package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions"
	"github.com/go-gitnest/GitNest/internal/actions/scheduler"
)

func TestRunnerProcessHandoffHasNoInheritedEnvironment(t *testing.T) {
	t.Setenv("GITNEST_DATABASE_URL", "fixture-database-value")
	t.Setenv("GITNEST_SECRET_KEY", "fixture-instance-key")
	t.Setenv("PRIVATE_CALLER_ENV", "fixture-caller-value")
	executable := filepath.Join(t.TempDir(), "runner")
	script := `#!/bin/sh
set -eu
test -z "${GITNEST_DATABASE_URL+x}${GITNEST_SECRET_KEY+x}${PRIVATE_CALLER_ENV+x}"
test -z "$(ls -A)"
IFS= read -r assignment
case "$assignment" in
  *fixture-database-value*|*fixture-instance-key*|*fixture-caller-value*) exit 6 ;;
  *'"version":1'*'"id":"leased-job"'*) ;;
  *) exit 7 ;;
esac
printf '%s\n' '{"kind":"begin","step":0,"id":"step"}'
printf '%s\n' '{"kind":"log","step":0,"data":"bWFza2VkIGxvZw=="}'
printf '%s\n' '{"kind":"end","step":0,"conclusion":"success"}'
printf '%s\n' '{"kind":"result","result":{"conclusion":"success"}}'
`
	if err := os.WriteFile(executable, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	log := &recordedLog{}
	result, err := NewProcess(executable).Run(ctx, actions.JobAssignment{
		Job: scheduler.Job{ID: "leased-job", JobID: "build"},
	}, log)
	if err != nil || result.Conclusion != actions.ConclusionSuccess ||
		strings.Join(log.events, "|") != "leased-job:step|leased-job:masked log|leased-job:success" {
		t.Fatalf("result %+v, log %+v, err %v", result, log.events, err)
	}
}

type recordedLog struct{ events []string }

func (r *recordedLog) BeginStep(_ context.Context, job string, _ int, id, _ string) error {
	r.events = append(r.events, job+":"+id)
	return nil
}

func (r *recordedLog) Write(_ context.Context, job string, _ int, data []byte) error {
	r.events = append(r.events, job+":"+string(data))
	return nil
}

func (r *recordedLog) EndStep(_ context.Context, job string, _ int, conclusion string) error {
	r.events = append(r.events, job+":"+conclusion)
	return nil
}
