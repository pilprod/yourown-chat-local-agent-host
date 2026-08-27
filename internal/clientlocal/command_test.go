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
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedprepare"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedproviderlogin"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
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

func TestBYDDoesNotRequireOrAutoDetectManagedAuthority(t *testing.T) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	workspace := t.TempDir()
	slot := makeBYDSlot(t, "agent-01")
	deps := testDependencies(workspace, stdout, stderr)
	deps.LoadManagedConfig = nil
	deps.LoadClusterProfile = nil
	deps.BuildManagedPlan = nil
	deps.LoadManagedRuntimePolicy = nil
	deps.BindManagedRuntimePolicy = nil
	deps.PrepareManaged = nil
	deps.LoadEnrollmentCredential = nil
	deps.EnrollManaged = nil
	deps.ConnectManaged = nil
	deps.RunManagedRuntime = nil
	t.Setenv("YOUROWN_CHAT_MANAGED_ACTIVATION", "sha256:"+strings.Repeat("a", 64))
	t.Setenv("KAGENT_CONFIG_JSON", `{"version":"v2"}`)

	if err := Execute(context.Background(), []string{
		"byd", "doctor", "--launcher", "native", "--instance-id", "agent-01",
		"--workspace", workspace, "--slot-directory", slot,
	}, deps); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "runner valid: launcher=native") || strings.Contains(stdout.String(), "managed") {
		t.Fatalf("BYD authority changed by managed ambient state: %q", stdout.String())
	}
}

func TestManagedPrepareBuildsExactOwnerPlanAndPolicyWithoutBYDOrClusterInputs(t *testing.T) {
	directory := t.TempDir()
	configPath := filepath.Join(directory, "managed.json")
	runtimePolicyPath := filepath.Join(directory, "runtime-policy.json")
	capacityRoot := filepath.Join(directory, "capacity")
	providerRoot := filepath.Join(directory, "provider-homes", "codex")
	writeOwnerJSON(t, configPath, managed.Config{
		Version: managed.ConfigVersionV3,
		Capacities: []managed.Capacity{{
			ID: "codex", Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative,
			SlotProfileID: "codex-native", Slots: 2, Root: capacityRoot,
		}},
	})
	writeOwnerJSON(t, runtimePolicyPath, map[string]any{
		"version": "v1",
		"capacities": []any{map[string]any{
			"id": "codex", "launcher": "native",
			"image":        "registry.example/client-local@sha256:" + strings.Repeat("a", 64),
			"providerHome": providerRoot, "stopTimeoutSeconds": 30,
			"native": map[string]any{
				"runtimeExecutable": "/opt/yourown-chat/client-local", "providerExecutable": "/opt/codex/codex",
				"fixedArgs": []string{"managed", "runtime", "serve"}, "readinessPortBase": 18080,
			},
		}},
	})
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	deps := testDependencies(directory, stdout, stderr)
	deps.BYD = bydctl.Dependencies{}
	called := false
	deps.PrepareManaged = func(ctx context.Context, plan managed.Plan, policy managedruntimepolicy.Policy) (managedprepare.Result, error) {
		called = true
		bound, err := managedruntimepolicy.Bind(policy, plan)
		if err != nil {
			return managedprepare.Result{}, err
		}
		if ctx == nil || plan.Capacities != 1 || len(plan.Slots) != 2 || len(bound.Slots) != 2 {
			t.Fatalf("managed prepare delegation = plan %#v bound %#v", plan, bound)
		}
		if plan.Slots[0].SlotDirectory != filepath.Join(capacityRoot, "slots", "codex-0000") ||
			bound.Slots[0].ProviderHome != filepath.Join(providerRoot, "codex-0000") {
			t.Fatalf("managed prepare changed owner paths: plan=%#v bound=%#v", plan.Slots[0], bound.Slots[0])
		}
		return managedprepare.Result{Capacities: 1, Slots: 2, Directories: 11}, nil
	}

	if err := Execute(context.Background(), []string{
		"managed", "prepare", "--config", configPath, "--runtime-policy", runtimePolicyPath,
	}, deps); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("managed prepare dependency was not called")
	}
	want := "managed local directories prepared: capacities=1 advertised-slots=2 directories=11\n"
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
	for _, private := range []string{directory, capacityRoot, providerRoot, configPath, runtimePolicyPath} {
		if strings.Contains(stdout.String(), private) {
			t.Fatalf("managed prepare stdout exposes private path %q: %q", private, stdout.String())
		}
	}
}

func TestManagedPrepareRequiresOnlyExplicitOwnerInputsAndRejectsPathOverrides(t *testing.T) {
	for _, test := range []struct {
		arguments []string
		want      string
	}{
		{arguments: []string{"managed", "prepare"}, want: "--config is required"},
		{arguments: []string{"managed", "prepare", "--config", "/owner/config"}, want: "--runtime-policy is required"},
		{arguments: []string{"managed", "prepare", "--workspace", "/cluster/value"}, want: "flag provided but not defined: -workspace"},
		{arguments: []string{"managed", "prepare", "--provider-home", "/cluster/value"}, want: "flag provided but not defined: -provider-home"},
		{arguments: []string{"managed", "prepare", "--cluster-profile", "/owner/profile"}, want: "flag provided but not defined: -cluster-profile"},
		{arguments: []string{"managed", "prepare", "--launcher", "native"}, want: "flag provided but not defined: -launcher"},
	} {
		stdout := &bytes.Buffer{}
		stderr := &bytes.Buffer{}
		err := Execute(context.Background(), test.arguments, testDependencies(t.TempDir(), stdout, stderr))
		if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("Execute(%v) error = %v, want %q", test.arguments, err, test.want)
		}
	}
}

func TestManagedProviderLoginBindsExactOwnerSlotAndInteractiveStreams(t *testing.T) {
	directory := t.TempDir()
	configPath := filepath.Join(directory, "managed.json")
	runtimePolicyPath := filepath.Join(directory, "runtime-policy.json")
	capacityRoot := filepath.Join(directory, "capacity")
	providerRoot := filepath.Join(directory, "provider-homes", "codex")
	writeOwnerJSON(t, configPath, managed.Config{
		Version: managed.ConfigVersionV3,
		Capacities: []managed.Capacity{{
			ID: "codex-native", Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative,
			SlotProfileID: "codex-native", Slots: 2, Root: capacityRoot,
		}},
	})
	writeOwnerJSON(t, runtimePolicyPath, map[string]any{
		"version": "v1",
		"capacities": []any{map[string]any{
			"id": "codex-native", "launcher": "native",
			"image":        "registry.example/client-local@sha256:" + strings.Repeat("a", 64),
			"providerHome": providerRoot, "stopTimeoutSeconds": 30,
			"native": map[string]any{
				"runtimeExecutable": "/opt/yourown-chat/client-local", "providerExecutable": "/opt/codex/codex",
				"fixedArgs": []string{"managed", "runtime", "serve"}, "readinessPortBase": 18080,
			},
		}},
	})
	stdin := strings.NewReader("interactive")
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	deps := testDependencies(directory, stdout, stderr)
	deps.Stdin = stdin
	deps.BYD = bydctl.Dependencies{}
	called := false
	deps.LoginManagedProvider = func(ctx context.Context, request managedproviderlogin.Request) error {
		called = true
		if ctx == nil || request.SlotID != "codex-native-0001" || !request.DeviceAuth || len(request.BoundPlan.Slots) != 2 {
			t.Fatalf("managed provider login request = %#v", request)
		}
		slot := request.BoundPlan.Slots[1]
		if slot.ID != request.SlotID || slot.ProviderHome != filepath.Join(providerRoot, request.SlotID) ||
			slot.Native == nil || slot.Native.ProviderExecutable != "/opt/codex/codex" {
			t.Fatalf("bound exact slot = %#v", slot)
		}
		if request.Streams.Stdin != stdin || request.Streams.Stdout != stdout || request.Streams.Stderr != stderr {
			t.Fatal("CLI did not pass inherited interactive streams")
		}
		return nil
	}

	if err := Execute(context.Background(), []string{
		"managed", "provider", "login", "--config", configPath, "--runtime-policy", runtimePolicyPath,
		"--slot", "codex-native-0001", "--device-auth",
	}, deps); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("managed provider login dependency was not called")
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("CLI added or captured provider output: stdout %q stderr %q", stdout.String(), stderr.String())
	}
}

func TestManagedProviderLoginRequiresOwnerInputsAndRejectsClusterOrPathOverrides(t *testing.T) {
	for _, test := range []struct {
		arguments []string
		want      string
	}{
		{arguments: []string{"managed", "provider", "login"}, want: "--config is required"},
		{arguments: []string{"managed", "provider", "login", "--config", "/owner/config"}, want: "--runtime-policy is required"},
		{arguments: []string{"managed", "provider", "login", "--config", "/owner/config", "--runtime-policy", "/owner/policy"}, want: "--slot is required"},
		{arguments: []string{"managed", "provider", "login", "--cluster-profile", "/cluster/profile"}, want: "flag provided but not defined: -cluster-profile"},
		{arguments: []string{"managed", "provider", "login", "--state-root", "/cluster/state"}, want: "flag provided but not defined: -state-root"},
		{arguments: []string{"managed", "provider", "login", "--workspace", "/cluster/workspace"}, want: "flag provided but not defined: -workspace"},
		{arguments: []string{"managed", "provider", "login", "--provider-home", "/cluster/home"}, want: "flag provided but not defined: -provider-home"},
		{arguments: []string{"managed", "provider", "login", "--provider-executable", "/cluster/codex"}, want: "flag provided but not defined: -provider-executable"},
		{arguments: []string{"managed", "provider", "login", "--launcher", "native"}, want: "flag provided but not defined: -launcher"},
		{arguments: []string{"managed", "provider", "login", "--container"}, want: "flag provided but not defined: -container"},
	} {
		stdout := &bytes.Buffer{}
		stderr := &bytes.Buffer{}
		err := Execute(context.Background(), test.arguments, testDependencies(t.TempDir(), stdout, stderr))
		if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("Execute(%v) error = %v, want %q", test.arguments, err, test.want)
		}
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
	for _, command := range []string{"run", "scale"} {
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

func TestManagedConnectBuildsOwnerPlanAndDelegatesWithoutBYD(t *testing.T) {
	directory := t.TempDir()
	configPath := filepath.Join(directory, "managed.json")
	clusterProfilePath := filepath.Join(directory, "cluster-profile.json")
	runtimePolicyPath := filepath.Join(directory, "runtime-policy.json")
	stateRoot := filepath.Join(directory, "registration")
	writeOwnerJSON(t, configPath, managed.Config{
		Version: managed.ConfigVersionV3,
		Capacities: []managed.Capacity{{
			ID: "codex", Runtime: materialize.ProviderCodex, Launcher: runner.ModeDocker,
			SlotProfileID: "codex-docker", Slots: 2, Root: filepath.Join(directory, "capacity"),
		}},
	})
	writeOwnerJSON(t, clusterProfilePath, map[string]any{
		"version": "v1", "id": "cluster-01", "brokerEndpoint": "https://broker.example.com",
		"tls": map[string]any{"trustMode": "system-roots"},
	})
	writeOwnerJSON(t, runtimePolicyPath, map[string]any{
		"version": "v1",
		"capacities": []any{map[string]any{
			"id": "codex", "launcher": "docker",
			"image":        "europe-west3-docker.pkg.dev/yourown-chat/docker-public/client-local@sha256:" + strings.Repeat("a", 64),
			"providerHome": filepath.Join(directory, "provider-homes", "codex"), "stopTimeoutSeconds": 30,
			"docker": map[string]any{"dockerExecutable": "/usr/local/bin/docker", "network": "bridge"},
		}},
	})
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	deps := testDependencies(directory, stdout, stderr)
	deps.BYD = bydctl.Dependencies{}
	called := false
	deps.ConnectManaged = func(ctx context.Context, profile managed.ClusterProfile, root string, plan managed.Plan, policy managedruntimepolicy.Policy) error {
		called = true
		bound, err := managedruntimepolicy.Bind(policy, plan)
		if err != nil {
			t.Fatal(err)
		}
		if ctx == nil || profile.ID() != "cluster-01" || root != stateRoot || plan.Capacities != 1 || len(plan.Slots) != 2 || len(bound.Slots) != 2 {
			t.Fatalf("managed connect delegation = profile %q root %q plan %#v", profile.ID(), root, plan)
		}
		for _, slot := range plan.Slots {
			if slot.Launcher != runner.ModeDocker || slot.Runtime != materialize.ProviderCodex {
				t.Fatalf("managed connect changed owner authority: %#v", slot)
			}
		}
		return nil
	}
	if err := Execute(context.Background(), []string{
		"managed", "connect", "--config", configPath, "--runtime-policy", runtimePolicyPath,
		"--cluster-profile", clusterProfilePath, "--state-root", stateRoot,
	}, deps); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("managed connect dependency was not called")
	}
	if stdout.Len() != 0 {
		t.Fatalf("managed connect exposed private state: %q", stdout.String())
	}
}

func TestManagedConnectRequiresExplicitInputsAndRejectsLauncherFlag(t *testing.T) {
	for _, test := range []struct {
		arguments []string
		want      string
	}{
		{arguments: []string{"managed", "connect"}, want: "--config is required"},
		{arguments: []string{"managed", "connect", "--config", "/owner/config"}, want: "--runtime-policy is required"},
		{arguments: []string{"managed", "connect", "--config", "/owner/config", "--runtime-policy", "/owner/policy"}, want: "--cluster-profile is required"},
		{arguments: []string{"managed", "connect", "--config", "/owner/config", "--runtime-policy", "/owner/policy", "--cluster-profile", "/owner/profile"}, want: "--state-root is required"},
		{arguments: []string{"managed", "connect", "--launcher", "native"}, want: "flag provided but not defined: -launcher"},
	} {
		stdout := &bytes.Buffer{}
		stderr := &bytes.Buffer{}
		err := Execute(context.Background(), test.arguments, testDependencies(t.TempDir(), stdout, stderr))
		if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("Execute(%v) error = %v, want %q", test.arguments, err, test.want)
		}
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
	configPath := filepath.Join(directory, "managed.json")
	runtimePolicyPath := filepath.Join(directory, "runtime-policy.json")
	clusterProfilePath := filepath.Join(directory, "cluster-profile.json")
	writeOwnerJSON(t, configPath, managed.Config{
		Version: managed.ConfigVersionV3,
		Capacities: []managed.Capacity{{
			ID: "codex", Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative,
			SlotProfileID: "codex-native", Slots: 1, Root: filepath.Join(directory, "capacity"),
		}},
	})
	writeOwnerJSON(t, runtimePolicyPath, map[string]any{
		"version": "v1",
		"capacities": []any{map[string]any{
			"id": "codex", "launcher": "native",
			"image":        "europe-west3-docker.pkg.dev/yourown-chat/docker-public/client-local@sha256:" + strings.Repeat("a", 64),
			"providerHome": filepath.Join(directory, "provider-homes", "codex"), "stopTimeoutSeconds": 30,
			"native": map[string]any{
				"runtimeExecutable": "/opt/yourown-chat/client-local", "providerExecutable": "/opt/codex/codex",
				"fixedArgs": []string{"managed", "runtime", "serve"}, "readinessPortBase": 18080,
			},
		}},
	})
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
	var receivedPlan managed.Plan
	var receivedPolicy managedruntimepolicy.Policy
	var receivedCredential *managed.EphemeralCredential
	deps.LoadEnrollmentCredential = func(path string) (*managed.EphemeralCredential, error) {
		if path != tokenPath {
			t.Fatalf("credential path = %q", path)
		}
		credential, err := managed.NewEphemeralCredential([]byte("ZW5yb2xsbWVudF9jcmVkZW50aWFs"))
		return &credential, err
	}
	deps.EnrollManaged = func(_ context.Context, profile managed.ClusterProfile, root string, plan managed.Plan, policy managedruntimepolicy.Policy, credential *managed.EphemeralCredential) error {
		receivedProfile = profile
		receivedRoot = root
		receivedPlan = plan
		receivedPolicy = policy
		receivedCredential = credential
		if bytes, ok := credential.Bytes(); !ok || string(bytes) != "ZW5yb2xsbWVudF9jcmVkZW50aWFs" {
			t.Fatal("enrollment dependency received no credential")
		}
		return nil
	}

	err := Execute(context.Background(), []string{
		"managed", "enroll", "--config", configPath, "--runtime-policy", runtimePolicyPath,
		"--cluster-profile", clusterProfilePath,
		"--state-root", stateRoot, "--enrollment-token-file", tokenPath,
	}, deps)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if receivedProfile.ID() != "cluster-01" || receivedRoot != stateRoot || len(receivedPlan.Slots) != 1 ||
		len(receivedPolicy.Capacities) != 1 || receivedCredential == nil {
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

	stdout.Reset()
	stderr.Reset()
	deps.EnrollManaged = func(context.Context, managed.ClusterProfile, string, managed.Plan, managedruntimepolicy.Policy, *managed.EphemeralCredential) error {
		return NewEnrollmentStoredCleanupWarning(errors.New("close failed"))
	}
	if err := Execute(context.Background(), []string{
		"managed", "enroll", "--config", configPath, "--runtime-policy", runtimePolicyPath,
		"--cluster-profile", clusterProfilePath, "--state-root", stateRoot, "--enrollment-token-file", tokenPath,
	}, deps); err != nil {
		t.Fatalf("stored enrollment cleanup warning became a retryable failure: %v", err)
	}
	if !strings.Contains(stdout.String(), "managed enrollment stored") ||
		!strings.Contains(stderr.String(), "local cleanup failed") || !strings.Contains(stderr.String(), "do not retry") {
		t.Fatalf("stored cleanup outcome = stdout %q stderr %q", stdout.String(), stderr.String())
	}
}

func TestManagedEnrollRequiresOwnerPlanInputsBeforeCredential(t *testing.T) {
	for _, test := range []struct {
		arguments []string
		want      string
	}{
		{arguments: []string{"managed", "enroll"}, want: "--config is required"},
		{arguments: []string{"managed", "enroll", "--config", "/owner/config"}, want: "--runtime-policy is required"},
		{arguments: []string{"managed", "enroll", "--config", "/owner/config", "--runtime-policy", "/owner/policy"}, want: "--cluster-profile is required"},
		{arguments: []string{"managed", "enroll", "--config", "/owner/config", "--runtime-policy", "/owner/policy", "--cluster-profile", "/owner/profile"}, want: "--state-root is required"},
		{arguments: []string{"managed", "enroll", "--config", "/owner/config", "--runtime-policy", "/owner/policy", "--cluster-profile", "/owner/profile", "--state-root", "/owner/state"}, want: "--enrollment-token-file is required"},
		{arguments: []string{"managed", "enroll", "--launcher", "native"}, want: "flag provided but not defined: -launcher"},
	} {
		err := Execute(context.Background(), test.arguments, testDependencies(t.TempDir(), &bytes.Buffer{}, &bytes.Buffer{}))
		if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("Execute(%v) error = %v, want %q", test.arguments, err, test.want)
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
		"  client-local managed prepare --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path>\n" +
		"  client-local managed provider login --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --slot <exact-id> [--device-auth]\n" +
		"  client-local managed enroll --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path> --state-root <absolute-private-directory> --enrollment-token-file <absolute-owner-only-path>\n" +
		"  client-local managed connect --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path> --state-root <absolute-private-directory>\n" +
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
		Stdin:                    strings.NewReader(""),
		Stdout:                   stdout,
		Stderr:                   stderr,
		LoadManagedConfig:        managed.LoadConfig,
		LoadClusterProfile:       managed.LoadClusterProfile,
		BuildManagedPlan:         managed.BuildPlan,
		LoadManagedRuntimePolicy: managedruntimepolicy.Load,
		BindManagedRuntimePolicy: managedruntimepolicy.Bind,
		PrepareManaged: func(context.Context, managed.Plan, managedruntimepolicy.Policy) (managedprepare.Result, error) {
			return managedprepare.Result{}, errors.New("unexpected managed prepare")
		},
		LoginManagedProvider: func(context.Context, managedproviderlogin.Request) error {
			return errors.New("unexpected managed provider login")
		},
		LoadEnrollmentCredential: func(string) (*managed.EphemeralCredential, error) {
			return nil, errors.New("unexpected enrollment credential load")
		},
		EnrollManaged: func(context.Context, managed.ClusterProfile, string, managed.Plan, managedruntimepolicy.Policy, *managed.EphemeralCredential) error {
			return errors.New("unexpected managed enrollment")
		},
		ConnectManaged: func(context.Context, managed.ClusterProfile, string, managed.Plan, managedruntimepolicy.Policy) error {
			return errors.New("unexpected managed connection")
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
