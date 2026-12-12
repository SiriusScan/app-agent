//go:build !unix

package valkey

import (
	"os/exec"
	"time"
)

const defaultGitWaitDelay = 3 * time.Second

func configureGitCommand(cmd *exec.Cmd) {
	cmd.WaitDelay = defaultGitWaitDelay
}
