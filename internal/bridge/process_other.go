//go:build !darwin && !linux

package bridge

import "os/exec"

func configureCommandCancellation(_ *exec.Cmd) {}
