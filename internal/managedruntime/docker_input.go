package managedruntime

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedherder"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimeinput"
)

const dockerInputContractVersion = "v1"

type dockerInputPaths struct {
	public string
	secret string
}

func inputPaths(config Config, generation uint64) dockerInputPaths {
	suffix := "-g" + strconv.FormatUint(generation, 10)
	return dockerInputPaths{
		public: filepath.Join(config.SlotDirectory, ".managed-runtime-input"+suffix),
		secret: filepath.Join(config.SlotDirectory, ".managed-runtime-secret"+suffix),
	}
}

func (launcher *dockerLauncher) prepareDockerInput(activation managedherder.Activation, token string, requireToken, allowDirectoryCreate bool) (dockerInputPaths, error) {
	paths := inputPaths(launcher.config, launcher.config.Generation)
	if err := validateDockerInputPaths(launcher.config, launcher.config.Generation, paths); err != nil {
		return dockerInputPaths{}, err
	}
	for _, path := range []string{paths.public, paths.secret} {
		var err error
		if allowDirectoryCreate {
			err = ensurePrivateInputDirectory(path)
		} else {
			err = validatePrivateInputDirectory(path)
		}
		if err != nil {
			return dockerInputPaths{}, err
		}
	}
	for path, content := range map[string][]byte{
		filepath.Join(paths.public, managedruntimeinput.ConfigFileName):     activation.ConfigJSON,
		filepath.Join(paths.public, managedruntimeinput.AgentCardFileName):  activation.AgentCardJSON,
		filepath.Join(paths.public, managedruntimeinput.ActivationFileName): []byte(activation.Digest()),
	} {
		var err error
		if allowDirectoryCreate {
			err = writeOrVerifyPrivateInput(path, content)
		} else {
			var matched bool
			matched, err = privateInputMatches(path, content)
			if err == nil && !matched {
				err = fmt.Errorf("managed Docker input file does not match the exact activation")
			}
		}
		if err != nil {
			return dockerInputPaths{}, err
		}
	}
	tokenPath := filepath.Join(paths.secret, managedruntimeinput.TransportFileName)
	if requireToken {
		if !readinessTokenPattern.MatchString(token) {
			return dockerInputPaths{}, fmt.Errorf("managed Docker input token is invalid")
		}
		if err := writeOrVerifyPrivateInput(tokenPath, []byte(token)); err != nil {
			return dockerInputPaths{}, err
		}
	} else if _, err := os.Lstat(tokenPath); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return dockerInputPaths{}, fmt.Errorf("managed Docker one-shot input was not consumed")
		}
		return dockerInputPaths{}, fmt.Errorf("inspect managed Docker one-shot input: %w", err)
	}
	if err := validateInputDirectoryEntries(paths.public, []string{
		managedruntimeinput.ActivationFileName,
		managedruntimeinput.AgentCardFileName,
		managedruntimeinput.ConfigFileName,
	}); err != nil {
		return dockerInputPaths{}, err
	}
	secretEntries := []string{}
	if requireToken {
		secretEntries = append(secretEntries, managedruntimeinput.TransportFileName)
	}
	if err := validateInputDirectoryEntries(paths.secret, secretEntries); err != nil {
		return dockerInputPaths{}, err
	}
	return paths, nil
}

func (launcher *dockerLauncher) verifyDockerInput(activation managedherder.Activation, token string, requireToken bool) error {
	paths := inputPaths(launcher.config, launcher.config.Generation)
	if err := validateDockerInputPaths(launcher.config, launcher.config.Generation, paths); err != nil {
		return err
	}
	for path, content := range map[string][]byte{
		filepath.Join(paths.public, managedruntimeinput.ConfigFileName):     activation.ConfigJSON,
		filepath.Join(paths.public, managedruntimeinput.AgentCardFileName):  activation.AgentCardJSON,
		filepath.Join(paths.public, managedruntimeinput.ActivationFileName): []byte(activation.Digest()),
	} {
		matched, err := privateInputMatches(path, content)
		if err != nil || !matched {
			return fmt.Errorf("managed Docker mounted input no longer matches the exact activation")
		}
	}
	if err := validateInputDirectoryEntries(paths.public, []string{
		managedruntimeinput.ActivationFileName,
		managedruntimeinput.AgentCardFileName,
		managedruntimeinput.ConfigFileName,
	}); err != nil {
		return err
	}
	tokenPath := filepath.Join(paths.secret, managedruntimeinput.TransportFileName)
	if requireToken {
		matched, err := privateInputMatches(tokenPath, []byte(token))
		if err != nil || !matched {
			return fmt.Errorf("managed Docker one-shot input does not match the durable lease")
		}
		return validateInputDirectoryEntries(paths.secret, []string{managedruntimeinput.TransportFileName})
	}
	if _, err := os.Lstat(tokenPath); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("managed Docker one-shot input was not consumed")
	}
	return validateInputDirectoryEntries(paths.secret, nil)
}

func validateDockerInputPaths(config Config, generation uint64, paths dockerInputPaths) error {
	want := inputPaths(config, generation)
	if paths != want || filepath.Dir(paths.public) != config.SlotDirectory || filepath.Dir(paths.secret) != config.SlotDirectory || paths.public == paths.secret {
		return fmt.Errorf("managed Docker input path is outside the exact slot generation")
	}
	if bytes.IndexAny([]byte(paths.public), ",\r\n") >= 0 || bytes.IndexAny([]byte(paths.secret), ",\r\n") >= 0 {
		return fmt.Errorf("managed Docker input path cannot be represented by the fixed mount contract")
	}
	return nil
}

func ensurePrivateInputDirectory(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create managed Docker input directory: %w", err)
		}
		info, err = os.Lstat(path)
	}
	return validatePrivateInputDirectoryInfo(path, info, err)
}

func validatePrivateInputDirectory(path string) error {
	info, err := os.Lstat(path)
	return validatePrivateInputDirectoryInfo(path, info, err)
}

func validatePrivateInputDirectoryInfo(path string, info os.FileInfo, err error) error {
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0o700 || !directoryOwnedByCurrentUser(info) {
		return fmt.Errorf("managed Docker input directory must be a current-owner-only real directory")
	}
	if err := validateNonWritableDirectoryParents(filepath.Dir(path), "managed Docker input"); err != nil {
		return err
	}
	return nil
}

func writeOrVerifyPrivateInput(path string, content []byte) error {
	if len(content) == 0 {
		return fmt.Errorf("managed Docker input file is empty")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		remove := true
		defer func() {
			_ = file.Close()
			if remove {
				_ = os.Remove(path)
			}
		}()
		if err := file.Chmod(0o600); err != nil {
			return fmt.Errorf("secure managed Docker input file: %w", err)
		}
		if _, err := file.Write(content); err != nil {
			return fmt.Errorf("write managed Docker input file: %w", err)
		}
		if err := file.Sync(); err != nil {
			return fmt.Errorf("sync managed Docker input file: %w", err)
		}
		if err := file.Close(); err != nil {
			return fmt.Errorf("close managed Docker input file: %w", err)
		}
		remove = false
		return syncDirectory(filepath.Dir(path))
	}
	if !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create managed Docker input file: %w", err)
	}
	matched, err := privateInputMatches(path, content)
	if err != nil {
		return err
	}
	if !matched {
		return fmt.Errorf("managed Docker input file does not match the exact activation")
	}
	return nil
}

func privateInputMatches(path string, content []byte) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !fileOwnedByCurrentUser(info) || info.Size() != int64(len(content)) {
		return false, fmt.Errorf("managed Docker input must be a current-owner-only regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("open managed Docker input: %w", err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return false, fmt.Errorf("managed Docker input identity changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(file, int64(len(content))+1))
	if err != nil {
		return false, fmt.Errorf("read managed Docker input: %w", err)
	}
	return bytes.Equal(raw, content), nil
}

func validateInputDirectoryEntries(directory string, expected []string) error {
	if err := validatePrivateInputDirectory(directory); err != nil {
		return err
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return fmt.Errorf("scan managed Docker input directory: %w", err)
	}
	if len(entries) != len(expected) {
		return fmt.Errorf("managed Docker input directory contains unexpected entries")
	}
	want := make(map[string]struct{}, len(expected))
	for _, name := range expected {
		want[name] = struct{}{}
	}
	for _, entry := range entries {
		if _, ok := want[entry.Name()]; !ok || entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("managed Docker input directory contains an unexpected entry")
		}
		info, err := os.Lstat(filepath.Join(directory, entry.Name()))
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !fileOwnedByCurrentUser(info) {
			return fmt.Errorf("managed Docker input entry is not a current-owner-only regular file")
		}
	}
	return nil
}

// cleanupDockerInput quarantines and removes only the two fixed direct children
// owned by the input contract. Callers must first establish definitive removal
// of the exact container; uncertain create paths deliberately retain both
// directories and the durable lease. Once the container is gone, contents are
// treated as untrusted because the runtime held a writable secret bind.
func (launcher *dockerLauncher) cleanupDockerInput(generation uint64) error {
	paths := inputPaths(launcher.config, generation)
	if err := validateDockerInputPaths(launcher.config, generation, paths); err != nil {
		return err
	}
	for _, source := range []string{paths.secret, paths.public} {
		quarantine := source + ".cleanup"
		if filepath.Dir(quarantine) != launcher.config.SlotDirectory {
			return fmt.Errorf("managed Docker input cleanup path is outside the exact slot")
		}
		if err := removeInputTreeNoFollow(quarantine); err != nil {
			return err
		}
		if _, err := os.Lstat(source); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return fmt.Errorf("inspect managed Docker input cleanup target: %w", err)
		}
		if err := os.Rename(source, quarantine); err != nil {
			return fmt.Errorf("quarantine managed Docker input: %w", err)
		}
		if err := syncDirectory(launcher.config.SlotDirectory); err != nil {
			return err
		}
		if err := removeInputTreeNoFollow(quarantine); err != nil {
			return err
		}
	}
	return syncDirectory(launcher.config.SlotDirectory)
}

// removeInputTreeNoFollow deletes an exact quarantined node without following
// symlinks. The container has already been definitively removed, so it cannot
// race new descendants into the tree. Same-owner host processes remain inside
// the local owner trust boundary.
func removeInputTreeNoFollow(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect quarantined managed Docker input: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("remove quarantined managed Docker input entry: %w", err)
		}
		return nil
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return fmt.Errorf("secure quarantined managed Docker input directory: %w", err)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("scan quarantined managed Docker input directory: %w", err)
	}
	for _, entry := range entries {
		if err := removeInputTreeNoFollow(filepath.Join(path, entry.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove quarantined managed Docker input directory: %w", err)
	}
	return nil
}
