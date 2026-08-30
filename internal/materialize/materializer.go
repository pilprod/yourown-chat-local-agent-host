package materialize

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

// ErrRevisionPinned reports an attempt to reuse a stateful slot with a
// different profile identity, version, revision, or canonical contents.
var ErrRevisionPinned = errors.New("runtime profile revision is already pinned to this slot")

const (
	executableVersionProbeTimeout = 10 * time.Second
	maxRevisionPinBytes           = 4 << 10
)

type Request struct {
	ProfilePath   string
	SlotDirectory string
	InstanceID    string
}

// Result contains only verified local paths. Callers must not include these
// paths or executable details in public status or Agent Cards.
type Result struct {
	ProfileID         string
	Revision          string
	RevisionDirectory string
	InstructionFile   string
	Home              string
	CodexHome         string
	ClaudeConfigDir   string
	CodexSkillsDir    string
	ClaudeSkillsDir   string
	Executables       []ResolvedExecutable
}

// ResolvedExecutable is a verified canonical path. Launchers decide how to
// pass it to their child; the authority-neutral materializer does not construct
// native environment variables or Docker arguments.
type ResolvedExecutable struct {
	Provider Provider
	Path     string
}

type Materializer struct {
	executor runner.Executor
}

func New(executor runner.Executor) *Materializer {
	return &Materializer{executor: executor}
}

func (m *Materializer) Materialize(ctx context.Context, request Request) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if m == nil || m.executor == nil {
		return Result{}, fmt.Errorf("runtime profile materializer executor is required")
	}
	if !profileIDPattern.MatchString(request.InstanceID) {
		return Result{}, fmt.Errorf("runtime slot instance ID must be a lowercase DNS label")
	}
	profile, err := LoadProfile(request.ProfilePath)
	if err != nil {
		return Result{}, err
	}
	slot, err := canonicalPrivateDirectory(request.SlotDirectory, "runtime slot directory")
	if err != nil {
		return Result{}, err
	}
	if filepath.Base(slot) != request.InstanceID {
		return Result{}, fmt.Errorf("runtime slot directory basename must match instance ID")
	}

	layout, err := ensurePrivateLayout(slot)
	if err != nil {
		return Result{}, err
	}
	resolvedExecutables, err := m.verifyExecutables(ctx, profile.Executables, layout)
	if err != nil {
		return Result{}, err
	}
	if err := claimRevisionPin(slot, layout.staging, profile); err != nil {
		return Result{}, err
	}

	revisionDirectory, err := materializeRevisionTree(layout.profiles, layout.staging, profile)
	if err != nil {
		return Result{}, err
	}
	for _, executable := range profile.Executables {
		switch executable.Provider {
		case ProviderCodex:
			if err := materializeSkills(layout.codexSkills, layout.staging, profile.Skills); err != nil {
				return Result{}, err
			}
		case ProviderClaude:
			if err := materializeSkills(layout.claudeSkills, layout.staging, profile.Skills); err != nil {
				return Result{}, err
			}
		}
	}

	resultExecutables := make([]ResolvedExecutable, 0, len(resolvedExecutables))
	for _, executable := range resolvedExecutables {
		resultExecutables = append(resultExecutables, ResolvedExecutable{Provider: executable.provider, Path: executable.path})
	}
	return Result{
		ProfileID:         profile.ProfileID,
		Revision:          profile.Revision,
		RevisionDirectory: revisionDirectory,
		InstructionFile:   filepath.Join(revisionDirectory, "instruction.md"),
		Home:              layout.home,
		CodexHome:         layout.codexHome,
		ClaudeConfigDir:   layout.claudeConfig,
		CodexSkillsDir:    layout.codexSkills,
		ClaudeSkillsDir:   layout.claudeSkills,
		Executables:       resultExecutables,
	}, nil
}

type privateLayout struct {
	slot         string
	home         string
	codexHome    string
	claudeConfig string
	codexSkills  string
	claudeSkills string
	profiles     string
	staging      string
	probeRoot    string
	probeHome    string
	probeCodex   string
	probeClaude  string
}

func ensurePrivateLayout(slot string) (privateLayout, error) {
	layout := privateLayout{
		slot:         slot,
		home:         filepath.Join(slot, "home"),
		codexHome:    filepath.Join(slot, "codex"),
		claudeConfig: filepath.Join(slot, "claude"),
		profiles:     filepath.Join(slot, "runtime-profiles"),
		staging:      filepath.Join(slot, ".runtime-profile-staging"),
	}
	for _, directory := range []string{
		layout.home,
		filepath.Join(layout.home, ".config"),
		filepath.Join(layout.home, ".cache"),
		filepath.Join(layout.home, ".local"),
		filepath.Join(layout.home, ".local", "share"),
		layout.codexHome,
		layout.claudeConfig,
		layout.profiles,
		layout.staging,
	} {
		if err := ensurePrivateDirectory(directory); err != nil {
			return privateLayout{}, err
		}
	}
	layout.codexSkills = filepath.Join(layout.home, ".agents", "skills")
	layout.claudeSkills = filepath.Join(layout.claudeConfig, "skills")
	for _, directory := range []string{filepath.Dir(layout.codexSkills), layout.codexSkills, layout.claudeSkills} {
		if err := ensurePrivateDirectory(directory); err != nil {
			return privateLayout{}, err
		}
	}

	probeRoot, err := os.MkdirTemp(layout.staging, ".version-probe-")
	if err != nil {
		return privateLayout{}, fmt.Errorf("create private executable version probe: %w", err)
	}
	if err := os.Chmod(probeRoot, 0o700); err != nil {
		_ = os.RemoveAll(probeRoot)
		return privateLayout{}, fmt.Errorf("secure executable version probe directory: %w", err)
	}
	layout.probeRoot = probeRoot
	layout.probeHome = filepath.Join(probeRoot, "home")
	layout.probeCodex = filepath.Join(probeRoot, "codex")
	layout.probeClaude = filepath.Join(probeRoot, "claude")
	for _, directory := range []string{layout.probeHome, layout.probeCodex, layout.probeClaude} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			_ = os.RemoveAll(probeRoot)
			return privateLayout{}, fmt.Errorf("create private executable version probe home: %w", err)
		}
	}
	return layout, nil
}

type resolvedExecutable struct {
	provider Provider
	path     string
}

func (m *Materializer) verifyExecutables(ctx context.Context, executables []Executable, layout privateLayout) ([]resolvedExecutable, error) {
	defer os.RemoveAll(layout.probeRoot)
	resolved := make([]resolvedExecutable, 0, len(executables))
	for _, executable := range executables {
		path, err := canonicalSecureFile(executable.Path, "runtime provider executable", false)
		if err != nil {
			return nil, fmt.Errorf("verify %s executable: %w", executable.Provider, err)
		}
		identity, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("verify %s executable identity: %w", executable.Provider, err)
		}
		digest, err := digestFile(path)
		if err != nil {
			return nil, fmt.Errorf("verify %s executable digest: %w", executable.Provider, err)
		}
		if digest != executable.SHA256 {
			return nil, fmt.Errorf("%s executable digest does not match runtime profile", executable.Provider)
		}
		if err := verifyStableExecutable(path, identity); err != nil {
			return nil, fmt.Errorf("verify %s executable stability: %w", executable.Provider, err)
		}
		probeContext, cancel := context.WithTimeout(ctx, executableVersionProbeTimeout)
		result, err := m.executor.Run(probeContext, runner.Command{
			Path:      path,
			Arguments: []string{"--version"},
			Directory: layout.probeRoot,
			Environment: []string{
				"HOME=" + layout.probeHome,
				"CODEX_HOME=" + layout.probeCodex,
				"CLAUDE_CONFIG_DIR=" + layout.probeClaude,
				"DISABLE_AUTOUPDATER=1",
			},
		})
		cancel()
		if err != nil {
			return nil, fmt.Errorf("verify %s executable version: %w", executable.Provider, err)
		}
		actualVersion := strings.TrimSpace(result.Stdout)
		if len(actualVersion) > 256 || actualVersion != executable.Version {
			return nil, fmt.Errorf("%s executable version does not match runtime profile", executable.Provider)
		}
		if err := verifyStableExecutable(path, identity); err != nil {
			return nil, fmt.Errorf("verify %s executable stability: %w", executable.Provider, err)
		}
		resolved = append(resolved, resolvedExecutable{provider: executable.Provider, path: path})
	}
	return resolved, nil
}

func verifyStableExecutable(path string, identity os.FileInfo) error {
	current, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(identity, current) || identity.Size() != current.Size() ||
		!identity.ModTime().Equal(current.ModTime()) || identity.Mode() != current.Mode() {
		return fmt.Errorf("runtime provider executable changed during verification")
	}
	return nil
}

type revisionPin struct {
	Version   string `json:"version"`
	ProfileID string `json:"profileId"`
	Revision  string `json:"revision"`
}

func claimRevisionPin(slot, stagingRoot string, profile Profile) error {
	path := filepath.Join(slot, ".runtime-profile.json")
	want := revisionPin{Version: profile.Version, ProfileID: profile.ProfileID, Revision: profile.Revision}
	if existing, err := loadRevisionPin(path); err == nil {
		if existing != want {
			return ErrRevisionPinned
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	raw, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		return fmt.Errorf("encode runtime profile pin: %w", err)
	}
	raw = append(raw, '\n')
	file, err := os.CreateTemp(stagingRoot, ".revision-pin-")
	if err != nil {
		return fmt.Errorf("stage runtime profile pin: %w", err)
	}
	temporaryPath := file.Name()
	defer func() {
		_ = file.Close()
		_ = os.Remove(temporaryPath)
	}()
	if err := os.Chmod(temporaryPath, 0o600); err != nil {
		return fmt.Errorf("secure staged runtime profile pin: %w", err)
	}
	if _, err := file.Write(raw); err != nil {
		return fmt.Errorf("write staged runtime profile pin: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync staged runtime profile pin: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close staged runtime profile pin: %w", err)
	}
	if err := os.Link(temporaryPath, path); errors.Is(err, os.ErrExist) {
		existing, loadErr := loadRevisionPin(path)
		if loadErr != nil {
			return loadErr
		}
		if existing != want {
			return ErrRevisionPinned
		}
		return nil
	} else if err != nil {
		return fmt.Errorf("publish runtime profile pin: %w", err)
	}
	return nil
}

func loadRevisionPin(path string) (revisionPin, error) {
	canonical, err := canonicalSecureFile(path, "runtime profile pin", true)
	if err != nil {
		var pathError *os.PathError
		if errors.As(err, &pathError) && errors.Is(pathError.Err, os.ErrNotExist) {
			return revisionPin{}, os.ErrNotExist
		}
		return revisionPin{}, err
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return revisionPin{}, fmt.Errorf("inspect runtime profile pin: %w", err)
	}
	if info.Size() > maxRevisionPinBytes {
		return revisionPin{}, fmt.Errorf("runtime profile pin exceeds %d bytes", maxRevisionPinBytes)
	}
	raw, err := readStableArtifact(canonical, info, info.Size())
	if err != nil {
		return revisionPin{}, fmt.Errorf("read runtime profile pin: %w", err)
	}
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return revisionPin{}, fmt.Errorf("decode runtime profile pin: %w", err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return revisionPin{}, fmt.Errorf("decode runtime profile pin: %w", err)
	}
	if err := requireExactKeys(keys, "version", "profileId", "revision"); err != nil {
		return revisionPin{}, fmt.Errorf("runtime profile pin %w", err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	var pin revisionPin
	if err := decoder.Decode(&pin); err != nil {
		return revisionPin{}, fmt.Errorf("decode runtime profile pin: %w", err)
	}
	if pin.Version != ProfileVersionV1 || !profileIDPattern.MatchString(pin.ProfileID) || !digestPattern.MatchString(pin.Revision) {
		return revisionPin{}, fmt.Errorf("runtime profile pin is invalid")
	}
	return pin, nil
}

func materializeRevisionTree(profilesRoot, stagingRoot string, profile Profile) (string, error) {
	directory := filepath.Join(profilesRoot, strings.TrimPrefix(profile.Revision, "sha256:"))
	files, err := revisionFiles(profile)
	if err != nil {
		return "", err
	}
	if err := materializeTree(directory, stagingRoot, files); err != nil {
		return "", fmt.Errorf("materialize immutable runtime profile: %w", err)
	}
	entries, err := os.ReadDir(profilesRoot)
	if err != nil {
		return "", fmt.Errorf("inspect immutable runtime profiles: %w", err)
	}
	for _, entry := range entries {
		if entry.Name() != filepath.Base(directory) {
			return "", fmt.Errorf("immutable runtime profiles contain an unmanaged revision entry")
		}
	}
	return directory, nil
}

func revisionFiles(profile Profile) (map[string][]byte, error) {
	raw, err := json.MarshalIndent(profile, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode materialized runtime profile: %w", err)
	}
	files := map[string][]byte{
		"profile.json":   append(raw, '\n'),
		"instruction.md": []byte(profile.Instruction.Content),
	}
	for _, skill := range profile.Skills {
		for _, file := range skill.Files {
			files[filepath.Join("skills", skill.Name, filepath.FromSlash(file.Path))] = []byte(file.Content)
		}
	}
	return files, nil
}

func materializeSkills(skillsRoot, stagingRoot string, skills []Skill) error {
	wanted := make(map[string]struct{}, len(skills))
	for _, skill := range skills {
		wanted[skill.Name] = struct{}{}
		files := make(map[string][]byte, len(skill.Files))
		for _, file := range skill.Files {
			files[filepath.FromSlash(file.Path)] = []byte(file.Content)
		}
		if err := materializeTree(filepath.Join(skillsRoot, skill.Name), stagingRoot, files); err != nil {
			return fmt.Errorf("materialize skill %q: %w", skill.Name, err)
		}
	}
	entries, err := os.ReadDir(skillsRoot)
	if err != nil {
		return fmt.Errorf("inspect materialized skills: %w", err)
	}
	for _, entry := range entries {
		if _, exists := wanted[entry.Name()]; !exists {
			return fmt.Errorf("materialized skills contain unmanaged entry %q", entry.Name())
		}
	}
	return nil
}

func materializeTree(destination, stagingRoot string, files map[string][]byte) error {
	if _, err := os.Lstat(destination); err == nil {
		return verifyTree(destination, files)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect destination tree: %w", err)
	}
	if err := ensurePrivateDirectory(filepath.Dir(destination)); err != nil {
		return err
	}
	if err := ensurePrivateDirectory(stagingRoot); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(stagingRoot, ".materialize-")
	if err != nil {
		return fmt.Errorf("create materialization stage: %w", err)
	}
	defer os.RemoveAll(stage)
	if err := os.Chmod(stage, 0o700); err != nil {
		return fmt.Errorf("secure materialization stage: %w", err)
	}
	paths := make([]string, 0, len(files))
	for relative := range files {
		paths = append(paths, relative)
	}
	sort.Strings(paths)
	for _, relative := range paths {
		target := filepath.Join(stage, relative)
		if err := mkdirAllPrivate(filepath.Dir(target), stage); err != nil {
			return err
		}
		if err := os.WriteFile(target, files[relative], 0o600); err != nil {
			return fmt.Errorf("write materialized artifact: %w", err)
		}
		if err := os.Chmod(target, 0o600); err != nil {
			return fmt.Errorf("secure materialized artifact: %w", err)
		}
	}
	if err := os.Rename(stage, destination); err != nil {
		if _, statErr := os.Lstat(destination); statErr == nil {
			return verifyTree(destination, files)
		}
		return fmt.Errorf("publish materialized artifacts: %w", err)
	}
	return verifyTree(destination, files)
}

func verifyTree(root string, files map[string][]byte) error {
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("inspect materialized tree: %w", err)
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() || rootInfo.Mode().Perm() != 0o700 {
		return fmt.Errorf("materialized tree must be a 0700 directory without symlinks")
	}
	seen := make(map[string]struct{}, len(files))
	err = filepath.WalkDir(root, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if current == root {
			return nil
		}
		relative, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("materialized tree contains a symbolic link")
		}
		if entry.IsDir() {
			if info.Mode().Perm() != 0o700 {
				return fmt.Errorf("materialized directory must use mode 0700")
			}
			return nil
		}
		content, expected := files[relative]
		if !expected {
			return fmt.Errorf("materialized tree contains an unmanaged file")
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			return fmt.Errorf("materialized artifact must be a regular file with mode 0600")
		}
		if info.Size() != int64(len(content)) {
			return fmt.Errorf("materialized artifact size does not match pinned profile")
		}
		actual, err := readStableArtifact(current, info, int64(len(content)))
		if err != nil {
			return err
		}
		if digestBytes(actual) != digestBytes(content) {
			return fmt.Errorf("materialized artifact digest does not match pinned profile")
		}
		seen[relative] = struct{}{}
		return nil
	})
	if err != nil {
		return err
	}
	if len(seen) != len(files) {
		return fmt.Errorf("materialized tree is missing pinned artifacts")
	}
	return nil
}

func readStableArtifact(path string, identity os.FileInfo, size int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(identity, opened) || opened.Size() != size {
		return nil, fmt.Errorf("materialized artifact changed while it was opened")
	}
	content, err := io.ReadAll(io.LimitReader(file, size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) != size {
		return nil, fmt.Errorf("materialized artifact changed while it was read")
	}
	after, err := file.Stat()
	if err != nil || !os.SameFile(identity, after) || after.Size() != size ||
		!identity.ModTime().Equal(after.ModTime()) || identity.Mode() != after.Mode() {
		return nil, fmt.Errorf("materialized artifact changed while it was read")
	}
	return content, nil
}

func ensurePrivateDirectory(directory string) error {
	if err := os.Mkdir(directory, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create private runtime directory: %w", err)
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return fmt.Errorf("inspect private runtime directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("private runtime path must be a directory without symlinks")
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("private runtime directory must use mode 0700")
	}
	return nil
}

func mkdirAllPrivate(directory, boundary string) error {
	relative, err := filepath.Rel(boundary, directory)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("materialized artifact escaped its stage")
	}
	current := boundary
	for _, component := range strings.Split(relative, string(filepath.Separator)) {
		if component == "." || component == "" {
			continue
		}
		current = filepath.Join(current, component)
		if err := ensurePrivateDirectory(current); err != nil {
			return err
		}
	}
	return nil
}

func digestFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", digest.Sum(nil)), nil
}
