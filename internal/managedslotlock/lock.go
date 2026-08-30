// Package managedslotlock provides cooperative cross-process ownership shared
// by managed runtime controllers and the explicit provider-login command. It
// is not a sandbox boundary against an owner-approved process running as the
// same OS user; that requires a separate OS sandbox or user identity.
package managedslotlock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	filename        = ".managed-runtime-slot.lock"
	quarantineState = "quarantined-v1\n"
)

var (
	ErrBusy        = errors.New("managed runtime slot is busy with another activation")
	ErrQuarantined = errors.New("managed runtime slot is quarantined after uncertain process cleanup")
)

// Lock owns the advisory lock on one exact owner-private slot. An empty file is
// ordinary coordination state; any non-empty content is a durable fail-closed
// quarantine after uncertain process cleanup. The open descriptor is the live
// ownership authority and process death releases its advisory lock.
type Lock struct {
	file          *os.File
	slotDirectory string
	mu            sync.Mutex
	released      bool
	once          sync.Once
	err           error
}

// Acquire takes exclusive ownership of one exact prepared slot. Callers must
// retain the lock until every process that can mutate the slot is quiescent.
func Acquire(slotID, slotDirectory string) (*Lock, error) {
	slot, err := canonicalOwnerPrivateSlot(slotID, slotDirectory)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(slot, filename)
	file, err := openSlotLockFile(path)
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
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !fileOwnedByCurrentUser(info) || !fileLinkCountOne(info) {
		return nil, fmt.Errorf("managed runtime slot lock must be a current-owner-only regular file")
	}
	if info.Size() != 0 {
		return nil, ErrQuarantined
	}
	linkInfo, err := os.Lstat(path)
	if err != nil || linkInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, linkInfo) {
		return nil, fmt.Errorf("managed runtime slot lock identity is unsafe")
	}
	if err := tryLockFile(file); err != nil {
		return nil, err
	}
	lockedInfo, statErr := file.Stat()
	lockedPathInfo, pathErr := os.Lstat(path)
	if statErr != nil || pathErr != nil || lockedPathInfo.Mode()&os.ModeSymlink != 0 ||
		!os.SameFile(info, lockedInfo) || !os.SameFile(lockedInfo, lockedPathInfo) {
		_ = unlockFile(file)
		return nil, fmt.Errorf("managed runtime slot lock identity changed while acquiring ownership")
	}
	if lockedInfo.Size() != 0 {
		_ = unlockFile(file)
		return nil, ErrQuarantined
	}
	closeOnError = false
	return &Lock{file: file, slotDirectory: slot}, nil
}

// Quarantine durably prevents cooperating client-local processes from taking
// this slot after process-group cleanup became uncertain. Recovery is explicit:
// the device owner must first prove no provider descendants remain, then remove
// the exact owner-only lock file before retrying.
func (lock *Lock) Quarantine() error {
	if lock == nil {
		return errors.New("managed runtime slot lock is unavailable for quarantine")
	}
	lock.mu.Lock()
	defer lock.mu.Unlock()
	if lock.released || lock.file == nil || lock.slotDirectory == "" {
		return errors.New("managed runtime slot lock is unavailable for quarantine")
	}
	// First make the file non-empty. Any later partial failure therefore remains
	// fail-closed for the next Acquire without requiring its contents to be read.
	if err := lock.file.Truncate(1); err != nil {
		return fmt.Errorf("persist managed runtime slot quarantine: %w", err)
	}
	if _, err := lock.file.WriteAt([]byte(quarantineState), 0); err != nil {
		return fmt.Errorf("persist managed runtime slot quarantine: %w", err)
	}
	if err := lock.file.Truncate(int64(len(quarantineState))); err != nil {
		return fmt.Errorf("persist managed runtime slot quarantine: %w", err)
	}
	if err := lock.file.Sync(); err != nil {
		return fmt.Errorf("sync managed runtime slot quarantine: %w", err)
	}
	// The file sync makes its contents durable; syncing the containing directory
	// also commits the lock-file directory entry when this Acquire created it.
	if err := syncSlotDirectory(lock.slotDirectory); err != nil {
		return fmt.Errorf("sync managed runtime slot quarantine directory: %w", err)
	}
	info, err := lock.file.Stat()
	if err != nil || info.Size() == 0 {
		return errors.New("managed runtime slot quarantine was not retained")
	}
	return nil
}

func (lock *Lock) Release() error {
	if lock == nil {
		return nil
	}
	lock.once.Do(func() {
		lock.mu.Lock()
		defer lock.mu.Unlock()
		unlockErr := unlockFile(lock.file)
		closeErr := lock.file.Close()
		lock.released = true
		if unlockErr != nil {
			lock.err = unlockErr
		} else if closeErr != nil {
			lock.err = fmt.Errorf("close managed runtime slot lock: %w", closeErr)
		}
	})
	return lock.err
}

func canonicalOwnerPrivateSlot(slotID, path string) (string, error) {
	const label = "managed runtime slot directory"
	if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path ||
		path == string(filepath.Separator) || strings.ContainsRune(path, '\x00') {
		return "", fmt.Errorf("%s must be an absolute normalized non-root path", label)
	}
	if filepath.Base(path) != slotID || slotID == "" || strings.TrimSpace(slotID) != slotID {
		return "", fmt.Errorf("managed runtime slot directory basename must match slot ID")
	}
	linkInfo, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", label, err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s must not be a symbolic link", label)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || filepath.Clean(resolved) != path {
		return "", fmt.Errorf("%s must not traverse symbolic links", label)
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() || !fileOwnedByCurrentUser(info) || info.Mode().Perm() != 0o700 {
		return "", fmt.Errorf("%s must be a current-owner-only directory", label)
	}
	if err := validateTrustedParents(filepath.Dir(path), label); err != nil {
		return "", err
	}
	return path, nil
}

func validateTrustedParents(directory, label string) error {
	for current := filepath.Clean(directory); ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return fmt.Errorf("inspect %s parent directory: %w", label, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !fileOwnedByTrustedUser(info) {
			return fmt.Errorf("%s parent directory ancestry is not owned by the current user or root", label)
		}
		if info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("%s parent directory ancestry is writable by group or other users", label)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
	}
}
