package clientlocal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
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
	plannedRoot := filepath.Join(directory, "advertised-but-not-created")
	config := managed.Config{
		Version: managed.ConfigVersionV3,
		Capacities: []managed.Capacity{{
			ID:            "codex",
			Runtime:       materialize.ProviderCodex,
			Launcher:      runner.ModeNative,
			SlotProfileID: "codex-native",
			Slots:         3,
			Root:          plannedRoot,
		}},
	}
	configPath := filepath.Join(directory, "managed.json")
	writeOwnerJSON(t, configPath, config)
	clusterProfilePath := filepath.Join(directory, "cluster-profile.json")
	writeOwnerJSON(t, clusterProfilePath, map[string]any{
		"version":        "v1",
		"id":             "cluster-01",
		"brokerEndpoint": "https://private-broker.example.com",
		"tls":            map[string]any{"trustMode": "system-roots"},
	})
	profile, err := managed.LoadClusterProfile(clusterProfilePath)
	if err != nil {
		t.Fatal(err)
	}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	deps := testDependencies(directory, stdout, stderr)
	deps.BYD = bydctl.Dependencies{}

	err = Execute(context.Background(), []string{"managed", "doctor", "--config", configPath, "--cluster-profile", clusterProfilePath}, deps)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	want := "managed configuration valid: cluster-profile-id=cluster-01 cluster-profile-revision=" + profile.Revision() + " capacities=1 advertised-slots=3\n"
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
	for _, private := range []string{directory, plannedRoot, "private-broker.example.com", "system-roots", configPath, clusterProfilePath} {
		if strings.Contains(stdout.String(), private) {
			t.Fatalf("stdout exposes private capacity detail %q: %q", private, stdout.String())
		}
	}
	if _, err := os.Stat(plannedRoot); !os.IsNotExist(err) {
		t.Fatalf("managed doctor touched planned root: stat error = %v", err)
	}
}

func TestManagedSurfaceRejectsUnimplementedCommands(t *testing.T) {
	for _, command := range []string{"run", "connect", "scale"} {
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

func TestManagedRuntimeDelegatesToPrivateChildSurface(t *testing.T) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	deps := testDependencies(t.TempDir(), stdout, stderr)
	called := false
	deps.RunManagedRuntime = func(ctx context.Context, arguments []string, gotStdout, gotStderr io.Writer) error {
		called = true
		if ctx == nil || !reflect.DeepEqual(arguments, []string{"serve", "--listen", "127.0.0.1:18081"}) || gotStdout != stdout || gotStderr != stderr {
			t.Fatalf("managed runtime delegation = %#v, %p, %p", arguments, gotStdout, gotStderr)
		}
		return nil
	}
	if err := Execute(context.Background(), []string{"managed", "runtime", "serve", "--listen", "127.0.0.1:18081"}, deps); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("managed runtime dependency was not called")
	}
}

func TestManagedEnrollConsumesExplicitCredentialAndPersistsThroughDependency(t *testing.T) {
	directory := t.TempDir()
	clusterProfilePath := filepath.Join(directory, "cluster-profile.json")
	writeOwnerJSON(t, clusterProfilePath, map[string]any{
		"version":        "v1",
		"id":             "cluster-01",
		"brokerEndpoint": "https://private-broker.example.com",
		"tls":            map[string]any{"trustMode": "system-roots"},
	})
	stateRoot := filepath.Join(directory, "registration")
	tokenPath := filepath.Join(directory, "enrollment-token")
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	deps := testDependencies(directory, stdout, stderr)
	var receivedProfile managed.ClusterProfile
	var receivedRoot string
	var receivedCredential *managed.EphemeralCredential
	deps.LoadEnrollmentCredential = func(path string) (*managed.EphemeralCredential, error) {
		if path != tokenPath {
			t.Fatalf("credential path = %q", path)
		}
		credential, err := managed.NewEphemeralCredential([]byte("ZW5yb2xsbWVudF9jcmVkZW50aWFs"))
		return &credential, err
	}
	deps.EnrollManaged = func(_ context.Context, profile managed.ClusterProfile, root string, credential *managed.EphemeralCredential) error {
		receivedProfile = profile
		receivedRoot = root
		receivedCredential = credential
		if bytes, ok := credential.Bytes(); !ok || string(bytes) != "ZW5yb2xsbWVudF9jcmVkZW50aWFs" {
			t.Fatal("enrollment dependency received no credential")
		}
		return nil
	}

	err := Execute(context.Background(), []string{
		"managed", "enroll", "--cluster-profile", clusterProfilePath,
		"--state-root", stateRoot, "--enrollment-token-file", tokenPath,
	}, deps)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if receivedProfile.ID() != "cluster-01" || receivedRoot != stateRoot || receivedCredential == nil {
		t.Fatalf("enrollment inputs were not forwarded")
	}
	if _, ok := receivedCredential.Bytes(); ok {
		t.Fatal("enrollment credential remained live after command return")
	}
	if got := stdout.String(); !strings.HasPrefix(got, "managed enrollment stored: cluster-profile-id=cluster-01 cluster-profile-revision=") {
		t.Fatalf("stdout = %q", got)
	}
	for _, private := range []string{directory, stateRoot, tokenPath, "private-broker.example.com", "ZW5yb2xsbWVudF9jcmVkZW50aWFs"} {
		if strings.Contains(stdout.String(), private) {
			t.Fatalf("stdout exposes private enrollment detail %q: %q", private, stdout.String())
		}
	}
}

func TestManagedDoctorRequiresExplicitConfig(t *testing.T) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	err := Execute(context.Background(), []string{"managed", "doctor"}, testDependencies(t.TempDir(), stdout, stderr))
	if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "--config is required") {
		t.Fatalf("Execute() error = %v", err)
	}
	configPath := filepath.Join(t.TempDir(), "managed.json")
	err = Execute(context.Background(), []string{"managed", "doctor", "--config", configPath}, testDependencies(t.TempDir(), stdout, stderr))
	if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "--cluster-profile is required") {
		t.Fatalf("Execute(--config only) error = %v", err)
	}
}

func TestHelpDescribesAuthorityModesAndExplicitEnrollment(t *testing.T) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	err := Execute(context.Background(), []string{"help"}, testDependencies(t.TempDir(), stdout, stderr))
	if err != nil {
		t.Fatalf("Execute(help) error = %v", err)
	}
	want := "Usage:\n" +
		"  client-local byd <doctor|run> [flags]\n" +
		"  client-local managed doctor --config <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path>\n" +
		"  client-local managed enroll --cluster-profile <absolute-owner-only-path> --state-root <absolute-private-directory> --enrollment-token-file <absolute-owner-only-path>\n" +
		"  client-local managed runtime serve --listen <loopback-ip:port> [--container]\n"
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
		Stdout:             stdout,
		Stderr:             stderr,
		LoadManagedConfig:  managed.LoadConfig,
		LoadClusterProfile: managed.LoadClusterProfile,
		BuildManagedPlan:   managed.BuildPlan,
		LoadEnrollmentCredential: func(string) (*managed.EphemeralCredential, error) {
			return nil, errors.New("unexpected enrollment credential load")
		},
		EnrollManaged: func(context.Context, managed.ClusterProfile, string, *managed.EphemeralCredential) error {
			return errors.New("unexpected managed enrollment")
		},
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
