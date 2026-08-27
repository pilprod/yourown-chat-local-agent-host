package managedruntime

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const slotLockFilename = ".managed-runtime-slot.lock"

// slotLifecycleLock serializes all controllers for one owner slot across host
// processes. The file is not state; the advisory lock on its open descriptor
// is the authority and is released automatically on process death.
type slotLifecycleLock struct {
	file *os.File
	once sync.Once
	err  error
}

func acquireSlotLifecycleLock(config Config) (*slotLifecycleLock, error) {
	slot, err := canonicalExistingDirectory(config.SlotDirectory, "managed runtime slot directory", true)
	if err != nil {
		return nil, err
	}
	if filepath.Base(slot) != config.SlotID {
		return nil, fmt.Errorf("managed runtime slot directory basename must match slot ID")
	}
	path := filepath.Join(slot, slotLockFilename)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open managed runtime slot lock: %w", err)
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			_ = file.Close()
		}
	}()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !fileOwnedByCurrentUser(info) {
		return nil, fmt.Errorf("managed runtime slot lock must be a current-owner-only regular file")
	}
	linkInfo, err := os.Lstat(path)
	if err != nil || linkInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, linkInfo) {
		return nil, fmt.Errorf("managed runtime slot lock identity is unsafe")
	}
	if err := tryLockFile(file); err != nil {
		return nil, err
	}
	closeOnError = false
	return &slotLifecycleLock{file: file}, nil
}

func (lock *slotLifecycleLock) Release() error {
	if lock == nil {
		return nil
	}
	lock.once.Do(func() {
		unlockErr := unlockFile(lock.file)
		closeErr := lock.file.Close()
		if unlockErr != nil {
			lock.err = unlockErr
		} else if closeErr != nil {
			lock.err = fmt.Errorf("close managed runtime slot lock: %w", closeErr)
		}
	})
	return lock.err
}
