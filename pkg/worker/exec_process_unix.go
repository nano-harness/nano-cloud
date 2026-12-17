//go:build !windows

package worker

import (
	"errors"
	"os/exec"
	"syscall"
)

func prepareExecCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return killExecCommand(cmd)
	}
	cmd.WaitDelay = cleanupTimeout
}

func killExecCommand(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
