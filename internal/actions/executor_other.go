//go:build !linux

package actions

import (
	"context"
	"errors"
	"os/exec"
)

var errIsolationUnavailable = errors.New("Actions execution requires a Linux runner with Bubblewrap")

func CheckIsolation(context.Context) error { return errIsolationUnavailable }

func sandboxCommand(stepCommand) (*exec.Cmd, error) { return nil, errIsolationUnavailable }

func runStepProcess(context.Context, *exec.Cmd) error { return errIsolationUnavailable }
