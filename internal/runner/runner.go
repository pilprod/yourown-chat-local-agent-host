// Package runner owns the local lifecycle boundary for one isolated agent-host
// slot. It intentionally does not provision credentials or expose process
// output; callers supply only execution configuration and inspect logical state.
package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Mode identifies how an agent-host slot is executed.
type Mode string

const (
	ModeNative Mode = "native"
	ModeDocker Mode = "docker"
)

// State is the lifecycle state reported by a Runner.
type State string

const (
	StateUnknown  State = "unknown"
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
	StateFailed   State = "failed"
)

var (
	// ErrAlreadyRunning is returned when Start is called for an active native
	// runner. Docker starts remain idempotent through Docker Compose.
	ErrAlreadyRunning = errors.New("runner is already running")
	instanceIDPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

// LogicalConfig identifies a stateful slot without exposing runner-specific
// configuration or credentials.
type LogicalConfig struct {
	Mode       Mode
	InstanceID string
	Workspace  string
}

// Status is a credential-free snapshot of runner lifecycle state.
type Status struct {
	State State
}

// Runner is the common lifecycle contract used by both CLI and UI callers.
// Implementations must keep the workspace fixed for their lifetime.
type Runner interface {
	Validate(context.Context) error
	Start(context.Context) error
	Stop(context.Context) error
	Status(context.Context) (Status, error)
	LogicalConfig() LogicalConfig
}

func canonicalLogicalConfig(config LogicalConfig, expected Mode) (LogicalConfig, error) {
	if config.Mode != expected {
		return LogicalConfig{}, fmt.Errorf("runner mode must be %q", expected)
	}
	if !instanceIDPattern.MatchString(config.InstanceID) {
		return LogicalConfig{}, fmt.Errorf("runner instance ID must be a 1-63 character lowercase DNS label")
	}
	if strings.TrimSpace(config.Workspace) == "" {
		return LogicalConfig{}, fmt.Errorf("runner workspace is required")
	}
	if !filepath.IsAbs(config.Workspace) {
		return LogicalConfig{}, fmt.Errorf("runner workspace must be an absolute path")
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(config.Workspace))
	if err != nil {
		return LogicalConfig{}, fmt.Errorf("resolve runner workspace: %w", err)
	}
	resolved = filepath.Clean(resolved)
	info, err := os.Stat(resolved)
	if err != nil {
		return LogicalConfig{}, fmt.Errorf("inspect runner workspace: %w", err)
	}
	if !info.IsDir() {
		return LogicalConfig{}, fmt.Errorf("runner workspace must be an existing directory")
	}
	config.Workspace = resolved
	return config, nil
}

func canonicalSecureRegularFile(path, label string, ownerOnly bool) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("%s is required", label)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s must be an absolute path", label)
	}
	clean := filepath.Clean(path)
	linkInfo, err := os.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", label, err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s must not be a symbolic link", label)
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", label, err)
	}
	resolved = filepath.Clean(resolved)
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s must be a regular file", label)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("%s must not be writable by group or other users", label)
	}
	if ownerOnly && info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s must not be accessible by group or other users", label)
	}
	if err := validateNonWritableParents(filepath.Dir(resolved), label); err != nil {
		return "", err
	}
	return resolved, nil
}

func canonicalPrivateDirectory(path, label string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("%s is required", label)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s must be an absolute path", label)
	}
	clean := filepath.Clean(path)
	linkInfo, err := os.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", label, err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s must not be a symbolic link", label)
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", label, err)
	}
	resolved = filepath.Clean(resolved)
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", label, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s must be an existing directory", label)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s must not be accessible by group or other users", label)
	}
	if err := validateNonWritableParents(filepath.Dir(resolved), label); err != nil {
		return "", err
	}
	return resolved, nil
}

func validateNonWritableParents(directory, label string) error {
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
