package managedruntime

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedherder"
)

const (
	dockerLeaseVersion      = "v3"
	dockerLeaseCreating     = "creating"
	dockerLeaseCreated      = "created"
	maximumDockerLeaseBytes = 8 << 10
)

// dockerLease is owner-private evidence that this implementation issued the
// exact immutable create policy for one activation. It is written before the
// Docker side effect so a host restart never has to trust self-declared
// container labels alone.
type dockerLease struct {
	Version        string `json:"version"`
	State          string `json:"state"`
	SlotID         string `json:"slotId"`
	Generation     uint64 `json:"generation"`
	Image          string `json:"image"`
	Activation     string `json:"activation"`
	Termination    string `json:"termination"`
	Policy         string `json:"policy"`
	InputContract  string `json:"inputContract"`
	ReadinessToken string `json:"readinessToken"`
	ContainerID    string `json:"containerId,omitempty"`
}

func newDockerLease(config Config, activation managedherder.Activation, token string) dockerLease {
	return dockerLease{
		Version: dockerLeaseVersion, State: dockerLeaseCreating,
		SlotID: config.SlotID, Generation: config.Generation,
		Image: activation.Image, Activation: activation.Digest(), Termination: activation.TerminationDigest(),
		Policy: policyDigest(config), InputContract: dockerInputContractVersion, ReadinessToken: token,
	}
}

func dockerLeasePath(config Config, generation uint64) string {
	return filepath.Join(config.SlotDirectory, ".managed-runtime-docker-lease-g"+strconv.FormatUint(generation, 10)+".json")
}

func dockerLeaseGenerations(config Config) ([]uint64, error) {
	entries, err := os.ReadDir(config.SlotDirectory)
	if err != nil {
		return nil, fmt.Errorf("scan managed Docker leases: %w", err)
	}
	const prefix = ".managed-runtime-docker-lease-g"
	const suffix = ".json"
	generations := make([]uint64, 0)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if !strings.HasSuffix(name, suffix) {
			return nil, fmt.Errorf("scan managed Docker leases: invalid lease filename")
		}
		raw := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
		generation, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || generation == 0 || strconv.FormatUint(generation, 10) != raw {
			return nil, fmt.Errorf("scan managed Docker leases: invalid lease generation")
		}
		generations = append(generations, generation)
	}
	slices.Sort(generations)
	return generations, nil
}

func (launcher *dockerLauncher) loadDockerLease(activation managedherder.Activation) (*dockerLease, error) {
	lease, err := launcher.loadDockerLeaseGeneration(launcher.config.Generation)
	if err != nil || lease == nil {
		return lease, err
	}
	if lease.Image != activation.Image || lease.Activation != activation.Digest() || lease.Termination != activation.TerminationDigest() {
		return nil, fmt.Errorf("managed Docker lease does not match the exact slot activation")
	}
	return lease, nil
}

func (launcher *dockerLauncher) loadDockerLeaseForTermination(activation managedherder.Activation) (*dockerLease, error) {
	lease, err := launcher.loadDockerLeaseGeneration(launcher.config.Generation)
	if err != nil || lease == nil {
		return lease, err
	}
	if lease.Image != activation.Image || lease.Termination != activation.TerminationDigest() {
		return nil, fmt.Errorf("managed Docker lease does not match the exact termination identity")
	}
	return lease, nil
}

func (launcher *dockerLauncher) loadDockerLeaseGeneration(generation uint64) (*dockerLease, error) {
	path := dockerLeasePath(launcher.config, generation)
	raw, err := readPrivateDockerLease(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var lease dockerLease
	if err := decoder.Decode(&lease); err != nil {
		return nil, fmt.Errorf("read managed Docker lease: invalid document")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("read managed Docker lease: invalid document")
	}
	canonical, err := json.Marshal(lease)
	if err != nil || !bytes.Equal(raw, canonical) {
		return nil, fmt.Errorf("read managed Docker lease: document is not canonical")
	}
	expected := launcher.config
	expected.Generation = generation
	if err := verifyDockerLeaseStructure(lease, expected); err != nil {
		return nil, err
	}
	return &lease, nil
}

func verifyDockerLeaseStructure(lease dockerLease, config Config) error {
	if lease.Version != dockerLeaseVersion || lease.SlotID != config.SlotID || lease.Generation != config.Generation ||
		lease.Image != config.Docker.Image || !pinnedImagePattern.MatchString(lease.Image) || lease.Policy != policyDigest(config) || lease.InputContract != dockerInputContractVersion || !stringsHasDigest(lease.Activation) || !stringsHasDigest(lease.Termination) ||
		!readinessTokenPattern.MatchString(lease.ReadinessToken) {
		return fmt.Errorf("managed Docker lease does not match the exact slot activation")
	}
	switch lease.State {
	case dockerLeaseCreating:
		if lease.ContainerID != "" {
			return fmt.Errorf("managed Docker creating lease has an invalid container identity")
		}
	case dockerLeaseCreated:
		if !containerIDPattern.MatchString(lease.ContainerID) {
			return fmt.Errorf("managed Docker created lease has an invalid container identity")
		}
	default:
		return fmt.Errorf("managed Docker lease state is invalid")
	}
	return nil
}

func readPrivateDockerLease(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !fileOwnedByCurrentUser(info) {
		return nil, fmt.Errorf("managed Docker lease must be a current-owner-only regular file")
	}
	if err := validateNonWritableDirectoryParents(filepath.Dir(path), "managed Docker lease"); err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open managed Docker lease: %w", err)
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil || !openedInfo.Mode().IsRegular() || openedInfo.Mode().Perm() != 0o600 || !fileOwnedByCurrentUser(openedInfo) || !os.SameFile(info, openedInfo) {
		return nil, fmt.Errorf("managed Docker lease identity changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maximumDockerLeaseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read managed Docker lease: %w", err)
	}
	if len(raw) == 0 || len(raw) > maximumDockerLeaseBytes {
		return nil, fmt.Errorf("read managed Docker lease: invalid size")
	}
	return raw, nil
}

func (launcher *dockerLauncher) writeDockerLease(lease dockerLease) error {
	if lease.Version != dockerLeaseVersion || lease.SlotID != launcher.config.SlotID || lease.Generation != launcher.config.Generation ||
		lease.Image != launcher.config.Docker.Image || !pinnedImagePattern.MatchString(lease.Image) || lease.Policy != policyDigest(launcher.config) || lease.InputContract != dockerInputContractVersion || !readinessTokenPattern.MatchString(lease.ReadinessToken) ||
		!stringsHasDigest(lease.Activation) || !stringsHasDigest(lease.Termination) {
		return fmt.Errorf("write managed Docker lease: invalid identity")
	}
	if lease.State == dockerLeaseCreating {
		if lease.ContainerID != "" {
			return fmt.Errorf("write managed Docker lease: invalid creating state")
		}
	} else if lease.State == dockerLeaseCreated {
		if !containerIDPattern.MatchString(lease.ContainerID) {
			return fmt.Errorf("write managed Docker lease: invalid created state")
		}
	} else {
		return fmt.Errorf("write managed Docker lease: invalid state")
	}
	raw, err := json.Marshal(lease)
	if err != nil || len(raw) > maximumDockerLeaseBytes {
		return fmt.Errorf("write managed Docker lease: encode document")
	}
	temporary, err := os.CreateTemp(launcher.config.SlotDirectory, ".managed-runtime-docker-lease-")
	if err != nil {
		return fmt.Errorf("write managed Docker lease: create temporary file: %w", err)
	}
	temporaryPath := temporary.Name()
	removeTemporary := true
	defer func() {
		_ = temporary.Close()
		if removeTemporary {
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(0o600); err != nil {
		return fmt.Errorf("write managed Docker lease: secure temporary file: %w", err)
	}
	if _, err := temporary.Write(raw); err != nil {
		return fmt.Errorf("write managed Docker lease: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		return fmt.Errorf("write managed Docker lease: sync temporary file: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("write managed Docker lease: close temporary file: %w", err)
	}
	if err := os.Rename(temporaryPath, dockerLeasePath(launcher.config, launcher.config.Generation)); err != nil {
		return fmt.Errorf("write managed Docker lease: publish: %w", err)
	}
	removeTemporary = false
	return syncDirectory(launcher.config.SlotDirectory)
}

func stringsHasDigest(value string) bool {
	return len(value) == 71 && value[:7] == "sha256:" && readinessTokenPattern.MatchString(value[7:])
}

func (launcher *dockerLauncher) removeDockerLease(generation uint64) error {
	path := dockerLeasePath(launcher.config, generation)
	if _, err := readPrivateDockerLease(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove managed Docker lease: %w", err)
	}
	return syncDirectory(launcher.config.SlotDirectory)
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("sync managed Docker lease directory: %w", err)
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync managed Docker lease directory: %w", err)
	}
	return nil
}
