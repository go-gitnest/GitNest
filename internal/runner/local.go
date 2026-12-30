// Package runner implements the local Actions runner handoff. A private pipe
// carries exactly one leased job and its events. The runner needs no server
// configuration or connection to PostgreSQL.
package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/go-gitnest/GitNest/internal/actions"
)

const (
	protocolVersion    = 1
	maxAssignmentBytes = 16 << 20
	maxEventBytes      = 96 << 10
)

type assignmentMessage struct {
	Version    int                   `json:"version"`
	Assignment actions.JobAssignment `json:"assignment"`
}

type event struct {
	Kind       string                 `json:"kind"`
	Step       int                    `json:"step"`
	ID         string                 `json:"id,omitempty"`
	Name       string                 `json:"name,omitempty"`
	Data       []byte                 `json:"data,omitempty"`
	Conclusion string                 `json:"conclusion,omitempty"`
	Result     *actions.JobCompletion `json:"result,omitempty"`
}

type Process struct {
	executable string
}

func NewProcess(executable string) *Process { return &Process{executable: executable} }

func (p *Process) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := p.command(ctx, "--check")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("Actions runner isolation probe failed: %w", err)
	}
	return nil
}

func (p *Process) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, p.executable, args...)
	cmd.Env = []string{"LANG=C.UTF-8"}
	// Give the runner a chance to terminate and reap its step before the
	// process deadline forces a kill.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func (p *Process) Run(ctx context.Context, assignment actions.JobAssignment, logs actions.StepLogSink) (actions.JobCompletion, error) {
	payload, err := json.Marshal(assignmentMessage{Version: protocolVersion, Assignment: assignment})
	if err != nil || len(payload) > maxAssignmentBytes {
		return actions.JobCompletion{}, errors.New("invalid or oversized Actions runner assignment")
	}
	workspace, err := os.MkdirTemp("", "gitnest-job-")
	if err != nil {
		return actions.JobCompletion{}, err
	}
	defer os.RemoveAll(workspace)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := p.command(ctx)
	cmd.Dir = workspace
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return actions.JobCompletion{}, err
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return actions.JobCompletion{}, err
	}
	if err := cmd.Start(); err != nil {
		stdout.Close()
		return actions.JobCompletion{}, err
	}
	result, readErr := exchange(ctx, stdin, stdout, payload, assignment.Job.ID, logs)
	if readErr != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return actions.JobCompletion{}, readErr
	}
	return result, waitErr
}

func exchange(ctx context.Context, stdin io.Writer, stdout io.Reader, payload []byte, jobID string, logs actions.StepLogSink) (actions.JobCompletion, error) {
	if _, err := stdin.Write(append(payload, '\n')); err != nil {
		return actions.JobCompletion{}, err
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 4096), maxEventBytes)
	var completion *actions.JobCompletion
	nextStep, activeStep := 0, -1
	for scanner.Scan() {
		var event event
		if completion != nil || json.Unmarshal(scanner.Bytes(), &event) != nil {
			return actions.JobCompletion{}, errors.New("invalid Actions runner event")
		}
		var err error
		switch event.Kind {
		case "begin":
			if activeStep != -1 || event.Step != nextStep {
				return actions.JobCompletion{}, errors.New("unexpected Actions runner step")
			}
			activeStep = event.Step
			err = logs.BeginStep(ctx, jobID, event.Step, event.ID, event.Name)
		case "log":
			if activeStep == -1 || event.Step != activeStep || len(event.Data) > actions.LogChunkBytes {
				return actions.JobCompletion{}, errors.New("invalid Actions runner log chunk")
			}
			err = logs.Write(ctx, jobID, event.Step, event.Data)
		case "end":
			if activeStep == -1 || event.Step != activeStep {
				return actions.JobCompletion{}, errors.New("unexpected Actions runner step conclusion")
			}
			activeStep, nextStep = -1, nextStep+1
			err = logs.EndStep(ctx, jobID, event.Step, event.Conclusion)
		case "result":
			if activeStep != -1 || event.Result == nil {
				return actions.JobCompletion{}, errors.New("incomplete Actions runner result")
			}
			completion = event.Result
		default:
			return actions.JobCompletion{}, errors.New("unknown Actions runner event")
		}
		if err != nil {
			return actions.JobCompletion{}, err
		}
	}
	if err := scanner.Err(); err != nil {
		return actions.JobCompletion{}, err
	}
	if completion == nil {
		return actions.JobCompletion{}, errors.New("Actions runner exited without a result")
	}
	return *completion, nil
}

// Serve executes one assignment in its current directory, a fresh workspace
// created by the control process. Closing the input pipe cancels the job.
func Serve(ctx context.Context, workspace string, input io.Reader, output io.Writer) error {
	var message assignmentMessage
	decoder := json.NewDecoder(io.LimitReader(input, maxAssignmentBytes+1))
	if err := decoder.Decode(&message); err != nil || message.Version != protocolVersion {
		return errors.New("invalid Actions runner assignment")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, input)
		cancel()
	}()
	job, encoder := message.Assignment, json.NewEncoder(output)
	result, _ := actions.ExecuteJob(ctx, job.Definition, job.Job, actions.ExecutorConfig{
		Workspace: workspace, RuntimeEnv: job.Environment, Secrets: job.Secrets, ForkNoSecrets: job.ForkNoSecrets,
		Inputs: job.Inputs, Vars: job.Vars, Logs: eventLog{encoder}, MaxLogBytes: job.LogByteLimit,
	})
	return encoder.Encode(event{Kind: "result", Result: &actions.JobCompletion{Conclusion: result.Conclusion, Error: result.Error}})
}

type eventLog struct{ encoder *json.Encoder }

func (l eventLog) BeginStep(_ context.Context, _ string, step int, id, name string) error {
	return l.encoder.Encode(event{Kind: "begin", Step: step, ID: id, Name: name})
}

func (l eventLog) Write(_ context.Context, _ string, step int, data []byte) error {
	return l.encoder.Encode(event{Kind: "log", Step: step, Data: data})
}

func (l eventLog) EndStep(_ context.Context, _ string, step int, conclusion string) error {
	return l.encoder.Encode(event{Kind: "end", Step: step, Conclusion: conclusion})
}
