//go:build !darwin && !linux

package managed

import (
	"fmt"
	"os"
)

func tryLockRegistrationFile(*os.File) error {
	return fmt.Errorf("managed registration process locking is unsupported on this platform")
}

func unlockRegistrationFile(*os.File) error { return nil }
