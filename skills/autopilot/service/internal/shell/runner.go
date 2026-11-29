// Package shell runs the commands of the workspace registry, such as a deploy check.
package shell

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

type Runner struct{}

func New() *Runner {
	return &Runner{}
}

// Run runs command with sh -c in its own process group, so the end of ctx stops the command and every child it
// started. Any exit but 0 is an error. The output is dropped: a registry command may print what must not be logged.
func (r *Runner) Run(ctx context.Context, command string) error {
	return run(exec.CommandContext(ctx, "sh", "-c", command))
}

// RunIn runs command as Run does, in dir, and appends its output to the file at logPath.
func (r *Runner) RunIn(ctx context.Context, dir, logPath, command string) error {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("cannot open log %s: %w", logPath, err)
	}
	defer f.Close()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Stdout = f
	cmd.Stderr = f
	return run(cmd)
}

func run(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// a child that outlives the kill must not hold the process open
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("command failed: %w", err)
	}
	return nil
}
