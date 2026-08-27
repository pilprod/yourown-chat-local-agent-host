package managed

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const registrationLockFileName = ".managed-registration.lock"

// ErrRegistrationBusy reports that another client-local process owns the
// enrollment/connect authority for the same durable registration root.
var ErrRegistrationBusy = errors.New("managed registration root is already in use")

// RegistrationLease is the process-wide advisory lock for one registration
// root. The persistent file is not authority; only the open locked descriptor
// is, so process death releases the lease automatically.
type RegistrationLease struct {
	file *os.File
	root string
	once sync.Once
	err  error
}

// OpenLeasedRegistrationStore acquires the process lease before the store can
// clean stale temporary files and binds both objects to the same resolved root.
func OpenLeasedRegistrationStore(rootPath string) (*RegistrationStore, *RegistrationLease, error) {
	lease, err := AcquireRegistrationLease(rootPath)
	if err != nil {
		return nil, nil, err
	}
	store, err := NewRegistrationStore(lease.root)
	if err != nil {
		_ = lease.Release()
		return nil, nil, err
	}
	return store, lease, nil
}

// AcquireRegistrationLease creates or validates an owner-private root and
// acquires its non-blocking process lock before RegistrationStore is opened.
// Callers must keep the lease for the complete enroll or Connect operation.
func AcquireRegistrationLease(rootPath string) (*RegistrationLease, error) {
	if strings.TrimSpace(rootPath) == "" || !filepath.IsAbs(rootPath) || filepath.Clean(rootPath) != rootPath ||
		strings.ContainsRune(rootPath, '\x00') || filepath.Clean(rootPath) == string(filepath.Separator) {
		return nil, fmt.Errorf("managed registration root must be an absolute normalized private path")
	}
	if err := os.Mkdir(rootPath, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create managed registration root: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return nil, fmt.Errorf("resolve managed registration root: %w", err)
	}
	resolved = filepath.Clean(resolved)
	if err := validateRegistrationRoot(resolved); err != nil {
		return nil, err
	}
	rootIdentity, err := os.Lstat(resolved)
	if err != nil {
		return nil, fmt.Errorf("inspect managed registration root: %w", err)
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return nil, fmt.Errorf("open managed registration root: %w", err)
	}
	defer root.Close()
	openedRoot, err := root.Stat(".")
	if err != nil || !os.SameFile(rootIdentity, openedRoot) {
		return nil, fmt.Errorf("managed registration root changed while it was opened")
	}

	identity, statErr := root.Lstat(registrationLockFileName)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect managed registration lock: %w", statErr)
	}
	if statErr == nil {
		if err := validateRegistrationFileInfo(identity, "managed registration lock"); err != nil {
			return nil, err
		}
	}
	file, err := root.OpenFile(registrationLockFileName, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open managed registration lock: %w", err)
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			_ = file.Close()
		}
	}()
	opened, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect opened managed registration lock: %w", err)
	}
	pathAfterOpen, err := root.Lstat(registrationLockFileName)
	if err != nil || pathAfterOpen.Mode()&os.ModeSymlink != 0 || !os.SameFile(opened, pathAfterOpen) {
		return nil, fmt.Errorf("managed registration lock identity is unsafe")
	}
	if err := validateRegistrationFileInfo(opened, "managed registration lock"); err != nil {
		return nil, err
	}
	if err := tryLockRegistrationFile(file); err != nil {
		return nil, err
	}
	closeOnError = false
	return &RegistrationLease{file: file, root: resolved}, nil
}

// Release relinquishes the process lease. It is idempotent.
func (lease *RegistrationLease) Release() error {
	if lease == nil {
		return nil
	}
	lease.once.Do(func() {
		if lease.file == nil {
			return
		}
		unlockErr := unlockRegistrationFile(lease.file)
		closeErr := lease.file.Close()
		if unlockErr != nil {
			lease.err = unlockErr
		} else if closeErr != nil {
			lease.err = fmt.Errorf("close managed registration lock: %w", closeErr)
		}
	})
	return lease.err
}
