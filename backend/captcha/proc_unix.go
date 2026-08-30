//go:build unix

package captcha

import (
	"os/exec"
	"syscall"
	"time"
)

// isolateCmd puts the process in its own group so we can kill chrome children with it.
func isolateCmd(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return killProcessGroup(cmd.Process.Pid)
	}
	cmd.WaitDelay = 3 * time.Second
}

func killProcessGroup(pid int) error {
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if err != nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	return nil
}

func forceKillCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = killProcessGroup(cmd.Process.Pid)
	_, _ = cmd.Process.Wait()
}
