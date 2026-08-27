package materialize

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestMaterializeCreatesPinnedPrivateRuntimeLayout(t *testing.T) {
	root := t.TempDir()
	slot := makePrivateSlot(t, root, "agent-01")
	trapHome := filepath.Join(root, "ambient-home")
	if err := os.Mkdir(trapHome, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := "must-not-be-copied-into-the-slot"
	writeTestArtifact(t, filepath.Join(trapHome, ".codex", "auth.json"), secret, 0o600)
	writeTestArtifact(t, filepath.Join(trapHome, ".claude", ".credentials.json"), secret, 0o600)
	t.Setenv("HOME", trapHome)

	claude := writeFakeExecutable(t, root, "fake-claude", "claude 9.9.9")
	codex := writeFakeExecutable(t, root, "fake-codex", "codex 8.8.8")
	profile := validProfile(t, claude, codex)
	profilePath := writeProfile(t, root, "profile.json", profile, 0o600)

	materializer := New(runner.NewOSExecutor())
	result, err := materializer.Materialize(context.Background(), Request{
		ProfilePath:   profilePath,
		SlotDirectory: slot,
		InstanceID:    "agent-01",
	})
	if err != nil {
		t.Fatalf("Materialize() error = %v", err)
	}

	canonicalSlot := mustCanonicalPath(t, slot)
	if result.ProfileID != profile.ProfileID || result.Revision != profile.Revision {
		t.Fatalf("result profile pin = %#v, want %q %q", result, profile.ProfileID, profile.Revision)
	}
	if result.Home != filepath.Join(canonicalSlot, "home") ||
		result.CodexHome != filepath.Join(canonicalSlot, "codex") ||
		result.ClaudeConfigDir != filepath.Join(canonicalSlot, "claude") {
		t.Fatalf("private homes = %#v", result)
	}
	wantExecutables := []ResolvedExecutable{
		{Provider: ProviderClaude, Path: mustCanonicalPath(t, claude)},
		{Provider: ProviderCodex, Path: mustCanonicalPath(t, codex)},
	}
	if !reflect.DeepEqual(result.Executables, wantExecutables) {
		t.Fatalf("executables = %#v, want %#v", result.Executables, wantExecutables)
	}

	assertPrivateDirectory(t, result.Home)
	assertPrivateDirectory(t, filepath.Join(result.Home, ".config"))
	assertPrivateDirectory(t, filepath.Join(result.Home, ".cache"))
	assertPrivateDirectory(t, filepath.Join(result.Home, ".local", "share"))
	assertPrivateDirectory(t, result.CodexHome)
	assertPrivateDirectory(t, result.ClaudeConfigDir)
	assertPrivateDirectory(t, result.RevisionDirectory)
	assertFileContentAndMode(t, result.InstructionFile, profile.Instruction.Content, 0o600)
	assertFileContentAndMode(t, filepath.Join(result.RevisionDirectory, "skills", "review", "SKILL.md"), profile.Skills[0].Files[0].Content, 0o600)
	assertFileContentAndMode(t, filepath.Join(result.CodexSkillsDir, "review", "SKILL.md"), profile.Skills[0].Files[0].Content, 0o600)
	assertFileContentAndMode(t, filepath.Join(result.ClaudeSkillsDir, "review", "SKILL.md"), profile.Skills[0].Files[0].Content, 0o600)
	assertFileContentAndMode(t, filepath.Join(canonicalSlot, ".runtime-profile.json"), "", 0o600)
	for _, mutableInstructionPath := range []string{
		filepath.Join(result.CodexHome, "AGENTS.md"),
		filepath.Join(result.CodexHome, "config.toml"),
		filepath.Join(result.ClaudeConfigDir, "CLAUDE.md"),
	} {
		if _, err := os.Lstat(mutableInstructionPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("instruction was copied into mutable auth/config home %q: %v", mutableInstructionPath, err)
		}
	}

	if _, err := os.Lstat(filepath.Join(result.CodexHome, "auth.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Codex credential was copied or auth home inspect failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(result.ClaudeConfigDir, ".credentials.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Claude credential was copied or auth home inspect failed: %v", err)
	}
	assertTreeExcludesText(t, slot, secret)

	second, err := materializer.Materialize(context.Background(), Request{
		ProfilePath: profilePath, SlotDirectory: slot, InstanceID: "agent-01",
	})
	if err != nil {
		t.Fatalf("idempotent Materialize() error = %v", err)
	}
	if !reflect.DeepEqual(second, result) {
		t.Fatalf("idempotent result = %#v, want %#v", second, result)
	}
}

func TestMaterializePinsRevisionBeforeRuntimeArtifacts(t *testing.T) {
	root := t.TempDir()
	slot := makePrivateSlot(t, root, "agent-01")
	claude := writeFakeExecutable(t, root, "fake-claude", "claude 1")
	codex := writeFakeExecutable(t, root, "fake-codex", "codex 1")
	first := validProfile(t, claude, codex)
	firstPath := writeProfile(t, root, "first.json", first, 0o600)
	materializer := New(runner.NewOSExecutor())
	if _, err := materializer.Materialize(context.Background(), Request{ProfilePath: firstPath, SlotDirectory: slot, InstanceID: "agent-01"}); err != nil {
		t.Fatal(err)
	}

	second := first
	second.Instruction = artifact("different instruction")
	second.Revision = mustRevision(t, second)
	secondPath := writeProfile(t, root, "second.json", second, 0o600)
	_, err := materializer.Materialize(context.Background(), Request{ProfilePath: secondPath, SlotDirectory: slot, InstanceID: "agent-01"})
	if !errors.Is(err, ErrRevisionPinned) {
		t.Fatalf("revision change error = %v, want ErrRevisionPinned", err)
	}
	assertFileContentAndMode(t,
		filepath.Join(slot, "runtime-profiles", strings.TrimPrefix(first.Revision, "sha256:"), "instruction.md"),
		first.Instruction.Content, 0o600)
}

func TestMaterializePreservesExistingSlotAuthenticationState(t *testing.T) {
	root := t.TempDir()
	slot := makePrivateSlot(t, root, "agent-01")
	codexAuth := filepath.Join(slot, "codex", "auth.json")
	claudeAuth := filepath.Join(slot, "claude", ".credentials.json")
	writeTestArtifact(t, codexAuth, "existing-codex-auth", 0o600)
	writeTestArtifact(t, claudeAuth, "existing-claude-auth", 0o600)
	claude := writeFakeExecutable(t, root, "fake-claude", "claude 1")
	codex := writeFakeExecutable(t, root, "fake-codex", "codex 1")
	profile := validProfile(t, claude, codex)
	profilePath := writeProfile(t, root, "profile.json", profile, 0o600)

	if _, err := New(runner.NewOSExecutor()).Materialize(context.Background(), Request{
		ProfilePath: profilePath, SlotDirectory: slot, InstanceID: "agent-01",
	}); err != nil {
		t.Fatal(err)
	}
	assertFileContentAndMode(t, codexAuth, "existing-codex-auth", 0o600)
	assertFileContentAndMode(t, claudeAuth, "existing-claude-auth", 0o600)
}

func TestMaterializePopulatesOnlyAllowlistedProviderSkills(t *testing.T) {
	root := t.TempDir()
	slot := makePrivateSlot(t, root, "agent-01")
	claude := writeFakeExecutable(t, root, "fake-claude", "claude 1")
	codex := writeFakeExecutable(t, root, "fake-codex", "codex 1")
	profile := validProfile(t, claude, codex)
	profile.Executables = profile.Executables[1:] // codex only
	profile.Revision = mustRevision(t, profile)
	profilePath := writeProfile(t, root, "profile.json", profile, 0o600)

	result, err := New(runner.NewOSExecutor()).Materialize(context.Background(), Request{
		ProfilePath: profilePath, SlotDirectory: slot, InstanceID: "agent-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Executables; len(got) != 1 || got[0].Provider != ProviderCodex {
		t.Fatalf("resolved executables = %#v, want codex only", got)
	}
	assertFileContentAndMode(t, filepath.Join(result.CodexSkillsDir, "review", "SKILL.md"), profile.Skills[0].Files[0].Content, 0o600)
	entries, err := os.ReadDir(result.ClaudeSkillsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("Claude skills were populated without a Claude executable: %#v", entries)
	}
}

func TestMaterializeConcurrentSameProfileIsIdempotent(t *testing.T) {
	root := t.TempDir()
	slot := makePrivateSlot(t, root, "agent-01")
	claude := writeFakeExecutable(t, root, "fake-claude", "claude 1")
	codex := writeFakeExecutable(t, root, "fake-codex", "codex 1")
	profile := validProfile(t, claude, codex)
	profilePath := writeProfile(t, root, "profile.json", profile, 0o600)
	executor := &gatedExecutor{
		Executor: runner.NewOSExecutor(),
		reached:  make(chan struct{}, 2),
		release:  make(chan struct{}),
	}

	errorsChannel := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := New(executor).Materialize(context.Background(), Request{
				ProfilePath: profilePath, SlotDirectory: slot, InstanceID: "agent-01",
			})
			errorsChannel <- err
		}()
	}
	<-executor.reached
	<-executor.reached
	close(executor.release)
	for range 2 {
		if err := <-errorsChannel; err != nil {
			t.Fatalf("concurrent Materialize() error = %v", err)
		}
	}

	entries, err := os.ReadDir(filepath.Join(slot, "runtime-profiles"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != strings.TrimPrefix(profile.Revision, "sha256:") {
		t.Fatalf("runtime profile revisions = %#v", entries)
	}
	staged, err := os.ReadDir(filepath.Join(slot, ".runtime-profile-staging"))
	if err != nil {
		t.Fatal(err)
	}
	if len(staged) != 0 {
		t.Fatalf("staging directory was not cleaned: %#v", staged)
	}
}

func TestMaterializeConcurrentDifferentProfilesPinsExactlyOne(t *testing.T) {
	root := t.TempDir()
	slot := makePrivateSlot(t, root, "agent-01")
	claude := writeFakeExecutable(t, root, "fake-claude", "claude 1")
	codex := writeFakeExecutable(t, root, "fake-codex", "codex 1")
	first := validProfile(t, claude, codex)
	second := first
	second.ProfileID = "other-profile"
	second.Instruction = artifact("other instruction")
	second.Revision = mustRevision(t, second)
	paths := []string{
		writeProfile(t, root, "first.json", first, 0o600),
		writeProfile(t, root, "second.json", second, 0o600),
	}
	executor := &gatedExecutor{
		Executor: runner.NewOSExecutor(),
		reached:  make(chan struct{}, 2),
		release:  make(chan struct{}),
	}

	errorsChannel := make(chan error, 2)
	for _, profilePath := range paths {
		go func() {
			_, err := New(executor).Materialize(context.Background(), Request{
				ProfilePath: profilePath, SlotDirectory: slot, InstanceID: "agent-01",
			})
			errorsChannel <- err
		}()
	}
	<-executor.reached
	<-executor.reached
	close(executor.release)
	successes := 0
	pinConflicts := 0
	for range 2 {
		err := <-errorsChannel
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrRevisionPinned):
			pinConflicts++
		default:
			t.Fatalf("concurrent Materialize() unexpected error = %v", err)
		}
	}
	if successes != 1 || pinConflicts != 1 {
		t.Fatalf("successes = %d, pin conflicts = %d", successes, pinConflicts)
	}
	entries, err := os.ReadDir(filepath.Join(slot, "runtime-profiles"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("published revisions = %#v, want exactly one", entries)
	}
}

func TestMaterializeVersionProbeHonorsCancellationBeforePinning(t *testing.T) {
	root := t.TempDir()
	slot := makePrivateSlot(t, root, "agent-01")
	claude := writeFakeExecutable(t, root, "fake-claude", "claude 1")
	codex := writeFakeExecutable(t, root, "fake-codex", "codex 1")
	profile := validProfile(t, claude, codex)
	profilePath := writeProfile(t, root, "profile.json", profile, 0o600)
	executor := &gatedExecutor{
		Executor: runner.NewOSExecutor(),
		reached:  make(chan struct{}, 1),
		release:  make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := New(executor).Materialize(ctx, Request{
			ProfilePath: profilePath, SlotDirectory: slot, InstanceID: "agent-01",
		})
		result <- err
	}()
	<-executor.reached
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("Materialize() error = %v, want context cancellation", err)
	}
	if _, err := os.Lstat(filepath.Join(slot, ".runtime-profile.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled probe pinned the slot: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(slot, ".runtime-profile-staging"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("canceled probe left staging artifacts: %#v", entries)
	}
}

func TestMaterializeRejectsTamperedOrUnmanagedRuntimeArtifacts(t *testing.T) {
	tests := []struct {
		name   string
		tamper func(*testing.T, string, Result)
		want   string
	}{
		{
			name: "changed skill contents",
			tamper: func(t *testing.T, _ string, result Result) {
				path := filepath.Join(result.Home, ".agents", "skills", "review", "SKILL.md")
				original, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(strings.Repeat("x", len(original))), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "digest does not match",
		},
		{
			name: "unmanaged skill",
			tamper: func(t *testing.T, _ string, result Result) {
				path := filepath.Join(result.ClaudeConfigDir, "skills", "unmanaged")
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			want: "unmanaged entry",
		},
		{
			name: "symlinked skill tree",
			tamper: func(t *testing.T, _ string, result Result) {
				destination := filepath.Join(result.Home, ".agents", "skills", "review")
				if err := os.RemoveAll(destination); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(result.RevisionDirectory, "skills", "review"), destination); err != nil {
					t.Skipf("symbolic links unavailable: %v", err)
				}
			},
			want: "without symlinks",
		},
		{
			name: "unmanaged revision",
			tamper: func(t *testing.T, _ string, result Result) {
				path := filepath.Join(filepath.Dir(result.RevisionDirectory), strings.Repeat("f", 64))
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			want: "unmanaged revision entry",
		},
		{
			name: "exposed artifact mode",
			tamper: func(t *testing.T, _ string, result Result) {
				if err := os.Chmod(result.InstructionFile, 0o640); err != nil {
					t.Fatal(err)
				}
			},
			want: "mode 0600",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			slot := makePrivateSlot(t, root, "agent-01")
			claude := writeFakeExecutable(t, root, "fake-claude", "claude 1")
			codex := writeFakeExecutable(t, root, "fake-codex", "codex 1")
			profile := validProfile(t, claude, codex)
			profilePath := writeProfile(t, root, "profile.json", profile, 0o600)
			materializer := New(runner.NewOSExecutor())
			result, err := materializer.Materialize(context.Background(), Request{ProfilePath: profilePath, SlotDirectory: slot, InstanceID: "agent-01"})
			if err != nil {
				t.Fatal(err)
			}
			test.tamper(t, slot, result)
			_, err = materializer.Materialize(context.Background(), Request{ProfilePath: profilePath, SlotDirectory: slot, InstanceID: "agent-01"})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("tamper error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestMaterializeVerifiesExecutableDigestVersionAndCanonicalFile(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, *Profile, string)
		want   string
	}{
		{
			name: "digest mismatch",
			mutate: func(_ *testing.T, profile *Profile, _ string) {
				profile.Executables[0].SHA256 = ComputeDigest([]byte("different"))
			},
			want: "digest does not match",
		},
		{
			name: "version mismatch",
			mutate: func(_ *testing.T, profile *Profile, _ string) {
				profile.Executables[0].Version = "claude other"
			},
			want: "version does not match",
		},
		{
			name: "symbolic link",
			mutate: func(t *testing.T, profile *Profile, root string) {
				alias := filepath.Join(root, "claude-link")
				if err := os.Symlink(profile.Executables[0].Path, alias); err != nil {
					t.Skipf("symbolic links unavailable: %v", err)
				}
				profile.Executables[0].Path = alias
			},
			want: "must not be a symbolic link",
		},
		{
			name: "group writable",
			mutate: func(t *testing.T, profile *Profile, _ string) {
				if err := os.Chmod(profile.Executables[0].Path, 0o720); err != nil {
					t.Fatal(err)
				}
			},
			want: "must not be writable",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			slot := makePrivateSlot(t, root, "agent-01")
			claude := writeFakeExecutable(t, root, "fake-claude", "claude 1")
			codex := writeFakeExecutable(t, root, "fake-codex", "codex 1")
			profile := validProfile(t, claude, codex)
			test.mutate(t, &profile, root)
			profile.Revision = mustRevision(t, profile)
			profilePath := writeProfile(t, root, "profile.json", profile, 0o600)
			_, err := New(runner.NewOSExecutor()).Materialize(context.Background(), Request{ProfilePath: profilePath, SlotDirectory: slot, InstanceID: "agent-01"})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Materialize() error = %v, want containing %q", err, test.want)
			}
			if _, statErr := os.Lstat(filepath.Join(slot, ".runtime-profile.json")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("failed executable validation pinned slot: %v", statErr)
			}
		})
	}
}

func TestLoadProfileRequiresOwnerOnlyExplicitFile(t *testing.T) {
	root := t.TempDir()
	claude := writeFakeExecutable(t, root, "fake-claude", "claude 1")
	codex := writeFakeExecutable(t, root, "fake-codex", "codex 1")
	profile := validProfile(t, claude, codex)
	path := writeProfile(t, root, "profile.json", profile, 0o644)
	if _, err := LoadProfile(path); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Fatalf("LoadProfile() error = %v, want owner-only rejection", err)
	}

	path = writeProfile(t, root, "secure-profile.json", profile, 0o600)
	alias := filepath.Join(root, "profile-link.json")
	if err := os.Symlink(path, alias); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	if _, err := LoadProfile(alias); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("LoadProfile(symlink) error = %v, want symlink rejection", err)
	}
}

func validProfile(t *testing.T, claudePath, codexPath string) Profile {
	t.Helper()
	profile := Profile{
		Version:   ProfileVersionV1,
		ProfileID: "local-review",
		Executables: []Executable{
			{Provider: ProviderClaude, Path: claudePath, SHA256: mustFileDigest(t, claudePath), Version: "claude 1"},
			{Provider: ProviderCodex, Path: codexPath, SHA256: mustFileDigest(t, codexPath), Version: "codex 1"},
		},
		Instruction: artifact("Review changes and report evidence.\n"),
		Skills: []Skill{{
			Name: "review",
			Files: []SkillFile{
				skillFile("SKILL.md", "# Review\nUse local evidence only.\n"),
				skillFile("references/checklist.md", "# Checklist\n- tests\n"),
			},
		}},
		MCPServers: []MCPServer{},
	}
	// Individual tests use different fake version strings.
	profile.Executables[0].Version = fakeExecutableVersion(t, claudePath)
	profile.Executables[1].Version = fakeExecutableVersion(t, codexPath)
	profile.Revision = mustRevision(t, profile)
	return profile
}

func artifact(content string) Artifact {
	return Artifact{Content: content, SHA256: ComputeDigest([]byte(content))}
}

func skillFile(relative, content string) SkillFile {
	return SkillFile{Path: relative, Content: content, SHA256: ComputeDigest([]byte(content))}
}

func writeFakeExecutable(t *testing.T, root, name, version string) string {
	t.Helper()
	path := filepath.Join(root, name)
	script := fmt.Sprintf(`#!/bin/sh
	case "$PWD" in */.runtime-profile-staging/.version-probe-*) ;; *) exit 40 ;; esac
	case "$HOME" in */.runtime-profile-staging/.version-probe-*/home) ;; *) exit 41 ;; esac
	case "$CODEX_HOME" in */.runtime-profile-staging/.version-probe-*/codex) ;; *) exit 42 ;; esac
	case "$CLAUDE_CONFIG_DIR" in */.runtime-profile-staging/.version-probe-*/claude) ;; *) exit 43 ;; esac
[ "$DISABLE_AUTOUPDATER" = "1" ] || exit 44
[ -z "${OPENAI_API_KEY+x}" ] || exit 45
[ -z "${ANTHROPIC_API_KEY+x}" ] || exit 46
printf '%%s\n' %q
`, version)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func fakeExecutableVersion(t *testing.T, executable string) string {
	t.Helper()
	probeRoot := filepath.Join(t.TempDir(), ".runtime-profile-staging", ".version-probe-test")
	if err := os.MkdirAll(probeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	result, err := runner.NewOSExecutor().Run(context.Background(), runner.Command{
		Path: executable, Arguments: []string{"--version"}, Directory: probeRoot, Environment: []string{
			"HOME=" + filepath.Join(probeRoot, "home"),
			"CODEX_HOME=" + filepath.Join(probeRoot, "codex"),
			"CLAUDE_CONFIG_DIR=" + filepath.Join(probeRoot, "claude"),
			"DISABLE_AUTOUPDATER=1",
		},
	})
	if err != nil {
		t.Fatalf("probe fake executable: %v", err)
	}
	return strings.TrimSpace(result.Stdout)
}

func mustFileDigest(t *testing.T, path string) string {
	t.Helper()
	digest, err := digestFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func mustRevision(t *testing.T, profile Profile) string {
	t.Helper()
	revision, err := ComputeRevision(profile)
	if err != nil {
		t.Fatal(err)
	}
	return revision
}

func writeProfile(t *testing.T, root, name string, profile Profile, mode os.FileMode) string {
	t.Helper()
	raw, err := json.MarshalIndent(profile, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, append(raw, '\n'), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func makePrivateSlot(t *testing.T, root, instanceID string) string {
	t.Helper()
	path := filepath.Join(root, instanceID)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeTestArtifact(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func assertPrivateDirectory(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		t.Fatalf("directory %q mode = %v, want private 0700 directory", path, info.Mode())
	}
}

func assertFileContentAndMode(t *testing.T, path, wantContent string, wantMode os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != wantMode {
		t.Fatalf("file %q mode = %v, want %v", path, info.Mode(), wantMode)
	}
	if wantContent == "" {
		return
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != wantContent {
		t.Fatalf("file %q content = %q, want %q", path, content, wantContent)
	}
}

func assertTreeExcludesText(t *testing.T, root, forbidden string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(content), forbidden) {
			return fmt.Errorf("forbidden ambient credential content found in %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func mustCanonicalPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(resolved)
}

type gatedExecutor struct {
	runner.Executor
	reached chan struct{}
	release chan struct{}
}

func (e *gatedExecutor) Run(ctx context.Context, command runner.Command) (runner.CommandResult, error) {
	select {
	case e.reached <- struct{}{}:
	default:
	}
	select {
	case <-e.release:
	case <-ctx.Done():
		return runner.CommandResult{}, ctx.Err()
	}
	return e.Executor.Run(ctx, command)
}
