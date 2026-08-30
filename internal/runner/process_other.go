//go:build !darwin && !linux

package runner

import (
	"errors"
	"os"
	"os/exec"
	"time"
)

func configureProcessGroup(_ *exec.Cmd) {}

func terminateProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return os.ErrProcessDone
	}
	return cmd.Process.Kill()
}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return os.ErrProcessDone
	}
	return cmd.Process.Kill()
}

func (*osProcess) WaitForProcessGroupExit(time.Duration) error {
	return errors.New("runner process-group waiting is unsupported on this platform")
}
