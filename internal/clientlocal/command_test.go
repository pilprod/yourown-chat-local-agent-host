package clientlocal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/bydctl"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestBYDDelegatesToSharedRunnerWithLauncherFlag(t *testing.T) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	workspace := t.TempDir()
	slot := makeBYDSlot(t, "agent-01")
	deps := testDependencies(workspace, stdout, stderr)

	err := Execute(context.Background(), []string{
		"byd", "doctor",
		"--launcher", "native",
		"--instance-id", "agent-01",
		"--workspace", workspace,
		"--slot-directory", slot,
	}, deps)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := stdout.String(); !strings.Contains(got, "runner valid: launcher=native instance=agent-01 state=stopped") {
		t.Fatalf("stdout = %q", got)
	}
	if strings.Contains(stdout.String(), "mode=native") {
		t.Fatalf("BYD output conflates authority and launcher: %q", stdout.String())
	}

	stderr.Reset()
	err = Execute(context.Background(), []string{"byd", "doctor", "--mode", "native"}, deps)
	if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "flag provided but not defined: -mode") {
		t.Fatalf("Execute(--mode) error = %v", err)
	}
}

func TestManagedDoctorValidatesPlanWithoutClaimingRuntimeReadiness(t *testing.T) {
	directory := t.TempDir()
	profilePath := writeClientLocalProfile(t, directory)
	plannedRoot := filepath.Join(directory, "planned-but-not-created")
	config := managed.Config{
		Version: managed.ConfigVersionV1,
		Capacities: []managed.Capacity{{
			ID:            "codex",
			Runtime:       materialize.ProviderCodex,
			Launcher:      runner.ModeNative,
			Replicas:      3,
			RunnerProfile: profilePath,
			Root:          plannedRoot,
		}},
	}
	configPath := filepath.Join(directory, "managed.json")
	writeOwnerJSON(t, configPath, config)
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	deps := testDependencies(directory, stdout, stderr)
	deps.BYD = bydctl.Dependencies{}

	err := Execute(context.Background(), []string{"managed", "doctor", "--config", configPath}, deps)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	wantLines := []string{
		"managed config valid: version=v1 capacities=1 planned-slots=3",
		"validation scope: owner config syntax, runnerProfile documents, selected-runtime mapping, and deterministic slot paths",
		"runtime readiness: not checked; no slot materialization, executable probes, provider authentication, launcher startup, enrollment, or cluster connectivity was performed",
	}
	for _, line := range wantLines {
		if !strings.Contains(stdout.String(), line) {
			t.Fatalf("stdout = %q, want line %q", stdout.String(), line)
		}
	}
	for _, private := range []string{directory, profilePath, plannedRoot, "sha256:"} {
		if strings.Contains(stdout.String(), private) {
			t.Fatalf("stdout exposes private profile detail %q: %q", private, stdout.String())
		}
	}
	if _, err := os.Stat(plannedRoot); !os.IsNotExist(err) {
		t.Fatalf("managed doctor touched planned root: stat error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, ".runtime-profile.json")); !os.IsNotExist(err) {
		t.Fatalf("managed doctor pinned a production slot: stat error = %v", err)
	}
}

func TestManagedSurfaceExposesOnlyDoctor(t *testing.T) {
	for _, command := range []string{"run", "enroll", "connect", "scale"} {
		t.Run(command, func(t *testing.T) {
			stdout := &bytes.Buffer{}
			stderr := &bytes.Buffer{}
			err := Execute(context.Background(), []string{"managed", command}, testDependencies(t.TempDir(), stdout, stderr))
			if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "unknown managed command") {
				t.Fatalf("Execute(%s) error = %v", command, err)
			}
			combined := stdout.String() + stderr.String()
			if strings.Contains(combined, "not implemented") || strings.Contains(combined, "coming soon") {
				t.Fatalf("managed surface advertises a placeholder: %q", combined)
			}
		})
	}
}

func TestManagedDoctorRequiresExplicitConfig(t *testing.T) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	err := Execute(context.Background(), []string{"managed", "doctor"}, testDependencies(t.TempDir(), stdout, stderr))
	if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "--config is required") {
		t.Fatalf("Execute() error = %v", err)
	}
}

func TestHelpDescribesAuthorityModesWithoutManagedLifecycle(t *testing.T) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	err := Execute(context.Background(), []string{"help"}, testDependencies(t.TempDir(), stdout, stderr))
	if err != nil {
		t.Fatalf("Execute(help) error = %v", err)
	}
	want := "Usage:\n" +
		"  client-local byd <doctor|run> [flags]\n" +
		"  client-local managed doctor --config <absolute-owner-only-path>\n"
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
}

func testDependencies(workingDirectory string, stdout, stderr *bytes.Buffer) Dependencies {
	return Dependencies{
		BYD: bydctl.Dependencies{
			Executor: &doctorExecutor{},
			Stdout:   stdout,
			Stderr:   stderr,
			WorkingDirectory: func() (string, error) {
				return workingDirectory, nil
			},
			LookupEnv:    func(string) (string, bool) { return "", false },
			PollInterval: time.Millisecond,
			StopTimeout:  time.Second,
		},
		Stdout:            stdout,
		Stderr:            stderr,
		LoadManagedConfig: managed.LoadConfig,
		BuildManagedPlan:  managed.BuildPlan,
	}
}

type doctorExecutor struct{}

func (*doctorExecutor) LookPath(string) (string, error) {
	return "/resolved/local-agent-host", nil
}

func (*doctorExecutor) Run(context.Context, runner.Command) (runner.CommandResult, error) {
	return runner.CommandResult{}, nil
}

func (*doctorExecutor) Start(context.Context, runner.Command) (runner.Process, error) {
	return nil, errors.New("unexpected start")
}

func makeBYDSlot(t *testing.T, id string) string {
	t.Helper()
	root := t.TempDir()
	slot := filepath.Join(root, id)
	for _, directory := range []string{slot, filepath.Join(slot, "codex"), filepath.Join(slot, "claude")} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return slot
}

func writeClientLocalProfile(t *testing.T, directory string) string {
	t.Helper()
	instruction := "trusted local instruction"
	profile := materialize.Profile{
		Version:   materialize.ProfileVersionV1,
		ProfileID: "client-local-test",
		Executables: []materialize.Executable{{
			Provider: materialize.ProviderCodex,
			Path:     "/opt/agent-clients/codex",
			SHA256:   "sha256:" + strings.Repeat("1", 64),
			Version:  "codex test",
		}},
		Instruction: materialize.Artifact{Content: instruction, SHA256: materialize.ComputeDigest([]byte(instruction))},
		Skills:      []materialize.Skill{},
		MCPServers:  []materialize.MCPServer{},
	}
	revision, err := materialize.ComputeRevision(profile)
	if err != nil {
		t.Fatal(err)
	}
	profile.Revision = revision
	path := filepath.Join(directory, "runner-profile.json")
	writeOwnerJSON(t, path, profile)
	return path
}

func writeOwnerJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
