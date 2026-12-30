package actions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const bubblewrap = "/usr/bin/bwrap"

// CheckIsolation probes the same namespace and mounts used for workflow code.
func CheckIsolation(ctx context.Context) error {
	workspace, err := os.MkdirTemp("", "gitnest-runner-probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workspace)
	cmd, err := isolatedCommand(workspace, ".", "/usr/bin/true", nil, nil)
	if err != nil {
		return err
	}
	if err := runStepProcess(ctx, cmd); err != nil {
		return errors.New("Actions runner isolation is unavailable (Bubblewrap with user, mount, PID and network namespaces is required)")
	}
	return nil
}

func sandboxCommand(step stepCommand) (*exec.Cmd, error) {
	name, args, err := shellCommand(step.shell, filepath.Join("/workspace", step.script))
	if err != nil {
		return nil, err
	}
	for _, executable := range shellPaths(name) {
		if info, err := os.Stat(executable); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return isolatedCommand(step.workspace, step.directory, executable, args, step.env)
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrShellUnavailable, name)
}

func shellPaths(name string) []string {
	switch name {
	case "python":
		return []string{"/usr/bin/python", "/usr/bin/python3"}
	case "pwsh":
		return []string{"/usr/bin/pwsh", "/opt/microsoft/powershell/7/pwsh"}
	default:
		return []string{"/usr/bin/" + name, "/bin/" + name}
	}
}

func isolatedCommand(workspace, directory, executable string, args []string, environment map[string]string) (*exec.Cmd, error) {
	if _, err := os.Stat(bubblewrap); err != nil {
		return nil, errors.New("Actions runner requires Bubblewrap at /usr/bin/bwrap")
	}
	options := []string{
		"--unshare-user", "--unshare-pid", "--unshare-net", "--unshare-ipc", "--unshare-uts",
		"--disable-userns", "--cap-drop", "ALL", "--die-with-parent", "--new-session", "--clearenv",
		"--proc", "/proc", "--dev", "/dev",
		"--ro-bind", "/usr/bin", "/usr/bin", "--ro-bind", "/usr/lib", "/usr/lib",
		"--ro-bind-try", "/usr/lib64", "/usr/lib64",
		"--ro-bind-try", "/opt/microsoft/powershell/7", "/opt/microsoft/powershell/7",
	}
	for _, name := range []string{"/bin", "/lib", "/lib64"} {
		if target, err := os.Readlink(name); err == nil {
			options = append(options, "--symlink", target, name)
		} else {
			options = append(options, "--ro-bind-try", name, name)
		}
	}
	options = append(options, "--bind", workspace, "/workspace", "--chdir", filepath.Join("/workspace", directory))
	// All step env goes through an anonymous fd. The wrapper itself gets no
	// workflow env, and the host command line never contains secret values.
	for key, value := range environment {
		if !validEnvName(key) || strings.ContainsRune(value, 0) {
			return nil, errors.New("invalid Actions step environment")
		}
		options = append(options, "--setenv", key, value)
	}
	fd, err := unix.MemfdCreate("gitnest-step-args", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, errors.New("could not prepare Actions process arguments")
	}
	file := os.NewFile(uintptr(fd), "gitnest-step-args")
	if _, err := file.WriteString(strings.Join(options, "\x00") + "\x00"); err != nil {
		file.Close()
		return nil, errors.New("could not write Actions process arguments")
	}
	if _, err := file.Seek(0, 0); err != nil {
		file.Close()
		return nil, errors.New("could not prepare Actions process arguments")
	}
	command := append([]string{"--args", "3", "--", executable}, args...)
	cmd := exec.Command(bubblewrap, command...)
	cmd.Dir = workspace
	cmd.Env = []string{"LANG=C.UTF-8"}
	cmd.ExtraFiles = []*os.File{file}
	return cmd, nil
}

func runStepProcess(ctx context.Context, cmd *exec.Cmd) error {
	closeFiles := func() {
		for _, file := range cmd.ExtraFiles {
			file.Close()
		}
	}
	if err := ctx.Err(); err != nil {
		closeFiles()
		return err
	}
	// The runner is a single-job process. Adopt and reap any descendants
	// orphaned when a process group is terminated.
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		closeFiles()
		return errors.New("could not configure Actions process reaping")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	err := cmd.Start()
	closeFiles()
	if err != nil {
		return errors.New("could not start Actions step process")
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if errors.Is(err, exec.ErrWaitDelay) {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			reapGroup(cmd.Process.Pid)
		}
		return err
	case <-ctx.Done():
		// Killing Bubblewrap also tears down the PID namespace, including
		// descendants that opened a session of their own.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		<-done
		reapGroup(cmd.Process.Pid)
		return ctx.Err()
	}
}

func reapGroup(group int) {
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		pid, err := unix.Wait4(-group, nil, unix.WNOHANG, nil)
		if err != nil && !errors.Is(err, unix.EINTR) {
			return
		}
		if pid == 0 {
			time.Sleep(5 * time.Millisecond)
		}
	}
}
