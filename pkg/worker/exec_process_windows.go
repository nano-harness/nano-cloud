//go:build windows

package worker

import "os/exec"

func prepareExecCommand(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		return killExecCommand(cmd)
	}
	cmd.WaitDelay = cleanupTimeout
}

func killExecCommand(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
