package managedruntime

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedconfig"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedherder"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
)

const (
	kagentCodexHomeMarker  = ".yourown-chat-managed-codex-home"
	kagentClaudeHomeMarker = ".yourown-chat-managed-claude-home"
)

func nativeArguments(config Config, activation managedherder.Activation) ([]string, error) {
	if !managedruntimecontract.IsKagentExternal(config.RuntimeContract) {
		return slices.Clone(config.Native.Arguments), nil
	}
	dataDirectory, err := prepareKagentActivationDirectory(config, activation)
	if err != nil {
		return nil, err
	}
	marker := kagentCodexHomeMarker
	if config.RuntimeContract == managedruntimecontract.KagentClaudeV1 {
		marker = kagentClaudeHomeMarker
	}
	if err := ensureKagentProviderHomeMarker(config.Native.ProviderHome, marker); err != nil {
		return nil, err
	}
	parsed, err := url.Parse(config.Native.ReadinessURL)
	if err != nil {
		return nil, fmt.Errorf("parse kagent external loopback endpoint: %w", err)
	}
	_, port, err := net.SplitHostPort(parsed.Host)
	if err != nil || port == "" {
		return nil, fmt.Errorf("kagent external loopback endpoint is invalid")
	}
	arguments := []string{
		"--mode=external-host", "--data-dir=" + dataDirectory, "--workspace=" + config.Workspace,
	}
	if config.Native.HostFilesystemAccess == managedruntimepolicy.HostFilesystemAccessRead {
		prefix, err := managedconfig.SkillRepositoryPrefixForRuntimeImage(config.Native.Image)
		if err != nil {
			return nil, fmt.Errorf("derive owner-approved skill repository prefix: %w", err)
		}
		arguments = append(arguments, "--skill-repository-prefix="+prefix)
	}
	switch config.RuntimeContract {
	case managedruntimecontract.KagentCodexV1:
		arguments = append(arguments, "--codex-home="+config.Native.ProviderHome, "--port="+port, "--codex-bin="+config.Native.ProviderExecutable)
	case managedruntimecontract.KagentClaudeV1:
		arguments = append(arguments, "--claude-home="+config.Native.ProviderHome, "--port="+port, "--claude-bin="+config.Native.ProviderExecutable)
	default:
		return nil, fmt.Errorf("kagent external runtime contract is unsupported")
	}
	return arguments, nil
}

func prepareKagentActivationDirectory(config Config, activation managedherder.Activation) (string, error) {
	digest := strings.TrimPrefix(activation.Digest(), "sha256:")
	if len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
		return "", fmt.Errorf("kagent external activation digest is invalid")
	}
	activationRoot := filepath.Join(config.SlotDirectory, "activations")
	actorRoot := filepath.Join(activationRoot, activation.ActorUID)
	dataDirectory := filepath.Join(actorRoot, digest)
	for _, directory := range []string{activationRoot, actorRoot, dataDirectory} {
		if err := os.Mkdir(directory, 0o700); err != nil && !os.IsExist(err) {
			return "", fmt.Errorf("create kagent external activation data directory: %w", err)
		}
		if _, err := canonicalExistingDirectory(directory, "kagent external activation data directory", true); err != nil {
			return "", err
		}
	}
	return dataDirectory, nil
}

func ensureKagentProviderHomeMarker(providerHome, markerName string) error {
	if markerName != kagentCodexHomeMarker && markerName != kagentClaudeHomeMarker {
		return fmt.Errorf("kagent external provider-home marker is invalid")
	}
	if _, err := canonicalExistingDirectory(providerHome, "kagent external provider home", true); err != nil {
		return err
	}
	marker := filepath.Join(providerHome, markerName)
	file, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		if syncErr := file.Sync(); syncErr != nil {
			_ = file.Close()
			return fmt.Errorf("sync kagent external provider-home marker: %w", syncErr)
		}
		if closeErr := file.Close(); closeErr != nil {
			return fmt.Errorf("close kagent external provider-home marker: %w", closeErr)
		}
	} else if !os.IsExist(err) {
		return fmt.Errorf("create kagent external provider-home marker: %w", err)
	}
	info, err := os.Lstat(marker)
	if err != nil {
		return fmt.Errorf("inspect kagent external provider-home marker: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !fileOwnedByCurrentUser(info) || info.Size() != 0 {
		return fmt.Errorf("kagent external provider-home marker must be an empty owner-only regular file")
	}
	return nil
}

func ensureKagentCodexHomeMarker(providerHome string) error {
	return ensureKagentProviderHomeMarker(providerHome, kagentCodexHomeMarker)
}
