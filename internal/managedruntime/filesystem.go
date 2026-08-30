package managedruntime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func canonicalExistingDirectory(path, label string, ownerOnly bool) (string, error) {
	if err := requireNormalizedAbsolute(path, label); err != nil {
		return "", err
	}
	linkInfo, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", label, err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s must not be a symbolic link", label)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", label, err)
	}
	if filepath.Clean(resolved) != path {
		return "", fmt.Errorf("%s must not traverse symbolic links", label)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", label, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s must be an existing directory", label)
	}
	if !directoryOwnedByCurrentUser(info) {
		return "", fmt.Errorf("%s must be owned by the current user", label)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("%s must not be writable by group or other users", label)
	}
	if ownerOnly && info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s must be owner-only", label)
	}
	if err := validateNonWritableDirectoryParents(filepath.Dir(path), label); err != nil {
		return "", err
	}
	return path, nil
}

func validateTrustedExecutable(path string) error {
	return validateTrustedExecutablePath(path, "native managed runtime executable")
}

func validateTrustedProviderExecutable(path string) error {
	return validateTrustedExecutablePath(path, "native managed provider executable")
}

func validateTrustedExecutablePath(path, label string) error {
	if err := requireNormalizedAbsolute(path, label); err != nil {
		return err
	}
	linkInfo, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", label, err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s must not be a symbolic link", label)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || filepath.Clean(resolved) != path {
		return fmt.Errorf("%s must not traverse symbolic links", label)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", label, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s must be an executable regular file", label)
	}
	if !fileOwnedByTrustedUser(info) || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s ownership is unsafe", label)
	}
	return validateNonWritableDirectoryParents(filepath.Dir(path), label)
}

func validateNonWritableDirectoryParents(directory, label string) error {
	for current := filepath.Clean(directory); ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err != nil {
			return fmt.Errorf("inspect %s parent directory: %w", label, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("%s parent path must be a directory", label)
		}
		if info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("%s parent directory %q must not be writable by group or other users", label, current)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
	}
}

func validateSlotFilesystem(config Config) error {
	slot, err := canonicalExistingDirectory(config.SlotDirectory, "managed runtime slot directory", true)
	if err != nil {
		return err
	}
	if filepath.Base(slot) != config.SlotID {
		return fmt.Errorf("managed runtime slot directory basename must match slot ID")
	}
	if config.Launcher == runner.ModeNative {
		workspace, err := canonicalExistingDirectory(config.Workspace, "native managed runtime workspace", false)
		if err != nil {
			return err
		}
		if pathContains(slot, workspace) || pathContains(workspace, slot) {
			return fmt.Errorf("native managed runtime workspace and private slot directory must not overlap")
		}
		if _, err := canonicalExistingDirectory(filepath.Join(slot, "home"), "native managed runtime home directory", true); err != nil {
			return err
		}
		providerHome, err := canonicalExistingDirectory(config.Native.ProviderHome, "native managed provider home", true)
		if err != nil {
			return err
		}
		if pathContains(slot, providerHome) || pathContains(providerHome, slot) || pathContains(workspace, providerHome) || pathContains(providerHome, workspace) {
			return fmt.Errorf("native managed provider home, workspace, and private slot directory must not overlap")
		}
		for _, executable := range []string{config.Native.Executable, config.Native.ProviderExecutable} {
			for _, writableBoundary := range []string{slot, workspace, providerHome} {
				if pathContains(writableBoundary, executable) {
					return fmt.Errorf("native managed executables must be outside writable slot, workspace, and provider home boundaries")
				}
			}
		}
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
