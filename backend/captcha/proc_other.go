//go:build !unix

package captcha

import "os/exec"

func isolateCmd(cmd *exec.Cmd) {}

func forceKillCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
}
