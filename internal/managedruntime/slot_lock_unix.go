//go:build darwin || linux

package managedruntime

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func tryLockFile(file *os.File) error {
	err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return fmt.Errorf("%w: another process owns the local slot lock", ErrSlotBusy)
	}
	if err != nil {
		return fmt.Errorf("lock managed runtime slot: %w", err)
	}
	return nil
}

func unlockFile(file *os.File) error {
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		return fmt.Errorf("unlock managed runtime slot: %w", err)
	}
	return nil
}
