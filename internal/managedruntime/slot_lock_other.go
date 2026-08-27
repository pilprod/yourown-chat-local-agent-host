//go:build !darwin && !linux

package managedruntime

import (
	"fmt"
	"os"
)

func tryLockFile(*os.File) error {
	return fmt.Errorf("managed runtime slot locking is unsupported on this platform")
}

func unlockFile(*os.File) error { return nil }
