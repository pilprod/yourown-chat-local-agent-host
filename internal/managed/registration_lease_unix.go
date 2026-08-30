//go:build darwin || linux

package managed

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func tryLockRegistrationFile(file *os.File) error {
	err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return ErrRegistrationBusy
	}
	if err != nil {
		return fmt.Errorf("lock managed registration root: %w", err)
	}
	return nil
}

func unlockRegistrationFile(file *os.File) error {
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		return fmt.Errorf("unlock managed registration root: %w", err)
	}
	return nil
}
