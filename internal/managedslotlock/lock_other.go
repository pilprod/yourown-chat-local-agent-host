//go:build !darwin && !linux

package managedslotlock

import (
	"fmt"
	"os"
)

func fileOwnedByCurrentUser(os.FileInfo) bool { return false }
func fileOwnedByTrustedUser(os.FileInfo) bool { return false }
func fileLinkCountOne(os.FileInfo) bool       { return false }

func openSlotLockFile(string) (*os.File, error) {
	return nil, fmt.Errorf("managed runtime slot locking is unsupported on this platform")
}

func tryLockFile(*os.File) error {
	return fmt.Errorf("managed runtime slot locking is unsupported on this platform")
}

func unlockFile(*os.File) error { return nil }

func syncSlotDirectory(string) error {
	return fmt.Errorf("managed runtime slot locking is unsupported on this platform")
}
