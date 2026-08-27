package managed

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ErrRegistrationBusy reports that another client-local process owns the
// enrollment/connect authority for the same durable registration root.
var ErrRegistrationBusy = errors.New("managed registration root is already in use")

// RegistrationLease is the process-wide advisory lock for one registration
// root inode. Only the open locked directory descriptor is authority, so
// process death releases the lease automatically and no replaceable lock-file
// inode can split ownership.
type RegistrationLease struct {
	file         *os.File
	root         string
	rootIdentity os.FileInfo
	once         sync.Once
	err          error
}

// OpenLeasedRegistrationStore acquires the process lease before the store can
// clean stale temporary files and binds both objects to the same resolved root.
func OpenLeasedRegistrationStore(rootPath string) (*RegistrationStore, *RegistrationLease, error) {
	lease, err := AcquireRegistrationLease(rootPath)
	if err != nil {
		return nil, nil, err
	}
	store, err := newRegistrationStore(lease.root, lease.rootIdentity)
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
	linkInfo, err := os.Lstat(rootPath)
	if err != nil {
		return nil, fmt.Errorf("inspect managed registration root: %w", err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("managed registration root must not be a symbolic link")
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

	file, err := os.Open(resolved)
	if err != nil {
		return nil, fmt.Errorf("open managed registration root lease: %w", err)
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			_ = file.Close()
		}
	}()
	opened, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect opened managed registration root lease: %w", err)
	}
	if !opened.IsDir() || !os.SameFile(rootIdentity, opened) || !os.SameFile(openedRoot, opened) {
		return nil, fmt.Errorf("managed registration root lease identity is unsafe")
	}
	if err := tryLockRegistrationFile(file); err != nil {
		return nil, err
	}
	closeOnError = false
	return &RegistrationLease{file: file, root: resolved, rootIdentity: opened}, nil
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
