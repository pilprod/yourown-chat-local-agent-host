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

// ValidateRegistrationRootIsolation rejects a durable registration root that
// is equal to, contains, or is contained by any agent-readable runtime root.
// Callers should validate both the owner-supplied path before creating it and
// the lease-resolved path after acquisition so a symbolic-link parent cannot
// alias a protected root.
func ValidateRegistrationRootIsolation(rootPath string, runtimeRoots ...string) error {
	if len(runtimeRoots) == 0 {
		return fmt.Errorf("managed registration isolation requires at least one managed runtime root")
	}
	resolvedRoot, err := resolveIsolationPath(rootPath, "managed registration root")
	if err != nil {
		return err
	}
	for _, runtimeRoot := range runtimeRoots {
		resolvedRuntimeRoot, err := resolveIsolationPath(runtimeRoot, "managed runtime isolation root")
		if err != nil {
			return err
		}
		if resolvedRoot == resolvedRuntimeRoot || pathContains(resolvedRoot, resolvedRuntimeRoot) || pathContains(resolvedRuntimeRoot, resolvedRoot) {
			return fmt.Errorf("managed registration root must not overlap managed capacity, slot, workspace, or provider-home roots")
		}
	}
	return nil
}

func resolveIsolationPath(value, label string) (string, error) {
	if strings.TrimSpace(value) == "" || !filepath.IsAbs(value) || filepath.Clean(value) != value ||
		strings.ContainsRune(value, '\x00') || filepath.Clean(value) == string(filepath.Separator) {
		return "", fmt.Errorf("%s must be an absolute normalized non-root path", label)
	}
	cursor := value
	suffix := make([]string, 0, 4)
	for {
		_, err := os.Lstat(cursor)
		if err == nil {
			resolved, err := filepath.EvalSymlinks(cursor)
			if err != nil {
				return "", fmt.Errorf("resolve %s: %w", label, err)
			}
			for index := len(suffix) - 1; index >= 0; index-- {
				resolved = filepath.Join(resolved, suffix[index])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("inspect %s: %w", label, err)
		}
		parent := filepath.Dir(cursor)
		if parent == cursor {
			return "", fmt.Errorf("resolve %s through an existing parent", label)
		}
		suffix = append(suffix, filepath.Base(cursor))
		cursor = parent
	}
}

// ValidateIsolation applies the registration isolation boundary to the exact
// resolved directory inode path held by this lease.
func (lease *RegistrationLease) ValidateIsolation(runtimeRoots ...string) error {
	if lease == nil || lease.file == nil || lease.root == "" {
		return fmt.Errorf("managed registration lease is unavailable")
	}
	return ValidateRegistrationRootIsolation(lease.root, runtimeRoots...)
}

// OpenIsolatedLeasedRegistrationStore validates the owner-supplied and
// lease-resolved paths before constructing RegistrationStore. This order is a
// security boundary: store construction may remove stale atomic-write files,
// so it must never run inside an agent-readable alias.
func OpenIsolatedLeasedRegistrationStore(rootPath string, runtimeRoots ...string) (*RegistrationStore, *RegistrationLease, error) {
	if err := ValidateRegistrationRootIsolation(rootPath, runtimeRoots...); err != nil {
		return nil, nil, err
	}
	lease, err := AcquireRegistrationLease(rootPath)
	if err != nil {
		return nil, nil, err
	}
	if err := lease.ValidateIsolation(runtimeRoots...); err != nil {
		return nil, nil, errors.Join(err, lease.Release())
	}
	store, err := newRegistrationStore(lease.root, lease.rootIdentity)
	if err != nil {
		return nil, nil, errors.Join(err, lease.Release())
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
