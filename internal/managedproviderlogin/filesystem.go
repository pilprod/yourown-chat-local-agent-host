package managedproviderlogin

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func canonicalOwnerPrivateDirectory(path, label string) (string, error) {
	if err := requireNormalizedAbsolute(path, label); err != nil {
		return "", err
	}
	info, err := inspectCanonicalPath(path, label)
	if err != nil {
		return "", err
	}
	if err := validateOwnerPrivateDirectoryInfo(info, label); err != nil {
		return "", err
	}
	if err := validateTrustedParents(filepath.Dir(path), label); err != nil {
		return "", err
	}
	return path, nil
}

func canonicalTrustedDirectory(path, label string) (string, error) {
	if err := requireNormalizedAbsolute(path, label); err != nil {
		return "", err
	}
	info, err := inspectCanonicalPath(path, label)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || !fileOwnedByTrustedUser(info) || info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("%s has unsafe type, ownership, or permissions", label)
	}
	if err := validateTrustedParents(filepath.Dir(path), label); err != nil {
		return "", err
	}
	return path, nil
}

func validateTrustedProviderExecutable(path string) error {
	if err := validateTrustedRegularFile(path, "managed provider login executable", true); err != nil {
		return err
	}
	return nil
}

func validateTrustedRegularFile(path, label string, executable bool) error {
	if err := requireNormalizedAbsolute(path, label); err != nil {
		return err
	}
	info, err := inspectCanonicalPath(path, label)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !fileOwnedByTrustedUser(info) || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s has unsafe type, ownership, or permissions", label)
	}
	if executable && info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s must be executable", label)
	}
	return validateTrustedParents(filepath.Dir(path), label)
}

func inspectCanonicalPath(path, label string) (os.FileInfo, error) {
	linkInfo, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", label, err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s must not be a symbolic link", label)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || filepath.Clean(resolved) != path {
		return nil, fmt.Errorf("%s must not traverse symbolic links", label)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", label, err)
	}
	return info, nil
}

func validateOwnerPrivateDirectoryInfo(info os.FileInfo, label string) error {
	if info == nil || !info.IsDir() {
		return fmt.Errorf("%s must be an existing directory", label)
	}
	if !fileOwnedByCurrentUser(info) {
		return fmt.Errorf("%s must be owned by the current user", label)
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("%s must use owner-private mode 0700", label)
	}
	return nil
}

func validateTrustedParents(directory, label string) error {
	for current := filepath.Clean(directory); ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return fmt.Errorf("inspect %s parent directory: %w", label, err)
		}
		if err := validateTrustedParentInfo(info, label); err != nil {
			return err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
	}
}

func validateTrustedParentInfo(info os.FileInfo, label string) error {
	if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !fileOwnedByTrustedUser(info) {
		return fmt.Errorf("%s parent ancestry is not owned by the current user or root", label)
	}
	if info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
		return fmt.Errorf("%s parent ancestry is writable by group or other users", label)
	}
	return nil
}

func requireNormalizedAbsolute(path, label string) error {
	if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path ||
		path == string(filepath.Separator) || strings.ContainsRune(path, '\x00') {
		return fmt.Errorf("%s must be an absolute normalized non-root path", label)
	}
	return nil
}

func pathContains(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}
