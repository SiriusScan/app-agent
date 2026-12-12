//go:build unix

package valkey

import (
	"os/exec"
	"syscall"
	"time"
)

const defaultGitWaitDelay = 3 * time.Second

// configureGitCommand isolates git in its own process group so cancelling or
// timing out the context terminates both git and any transport/credential
// helper subprocesses that might otherwise keep stdout/stderr pipes open.
func configureGitCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = defaultGitWaitDelay
}
