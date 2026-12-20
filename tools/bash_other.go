//go:build !unix

package tools

import (
	"os/exec"
	"time"
)

func configureCommand(cmd *exec.Cmd) {
	cmd.WaitDelay = 500 * time.Millisecond
}
