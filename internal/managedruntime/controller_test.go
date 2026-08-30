package managedruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-substrate/substrate/pkg/proto/ateletpb"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedherder"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedslotlock"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedtransport"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

const (
	testSlotID    = "codex-native-0000"
	testWorkerUID = "11111111-1111-4111-8111-111111111111"
	testActorUID  = "22222222-2222-4222-8222-222222222222"
	testImage     = "registry.example/coding-agent@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testDockerID  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type activationCapture struct {
	activation managedherder.Activation
}

func (capture *activationCapture) Start(_ context.Context, activation managedherder.Activation) error {
	capture.activation = activation
	return nil
}

func (*activationCapture) Stop(context.Context, managedherder.Activation) error { return nil }
func (capture *activationCapture) RecoverStop(_ context.Context, activation managedherder.Activation) error {
	capture.activation = activation
	return nil
}

type fakeProbe struct {
	mu           sync.Mutex
	expectations []ReadinessExpectation
	gate         <-chan struct{}
	err          error
}

func (probe *fakeProbe) Wait(ctx context.Context, expectation ReadinessExpectation) error {
	probe.mu.Lock()
	probe.expectations = append(probe.expectations, expectation)
	gate := probe.gate
	err := probe.err
	probe.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func (probe *fakeProbe) setError(err error) {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	probe.err = err
}

func (probe *fakeProbe) calls() []ReadinessExpectation {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	return slices.Clone(probe.expectations)
}

type fakeExecutor struct {
	mu       sync.Mutex
	lookPath string
	lookErr  error
	run      func(context.Context, runner.Command) (runner.CommandResult, error)
	start    func(context.Context, runner.Command) (runner.Process, error)
	runs     []runner.Command
	starts   []runner.Command
}

func (executor *fakeExecutor) LookPath(string) (string, error) {
	if executor.lookErr != nil {
		return "", executor.lookErr
	}
	return executor.lookPath, nil
}

func (executor *fakeExecutor) Run(ctx context.Context, command runner.Command) (runner.CommandResult, error) {
	executor.mu.Lock()
	executor.runs = append(executor.runs, cloneCommand(command))
	executor.mu.Unlock()
	if executor.run == nil {
		return runner.CommandResult{}, fmt.Errorf("unexpected Run")
	}
	return executor.run(ctx, command)
}

func (executor *fakeExecutor) Start(ctx context.Context, command runner.Command) (runner.Process, error) {
	executor.mu.Lock()
	executor.starts = append(executor.starts, cloneCommand(command))
	executor.mu.Unlock()
	if executor.start == nil {
		return nil, fmt.Errorf("unexpected Start")
	}
	return executor.start(ctx, command)
}

func (executor *fakeExecutor) startCommands() []runner.Command {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	result := make([]runner.Command, len(executor.starts))
	for index := range executor.starts {
		result[index] = cloneCommand(executor.starts[index])
	}
	return result
}

func (executor *fakeExecutor) runCommands() []runner.Command {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	result := make([]runner.Command, len(executor.runs))
	for index := range executor.runs {
		result[index] = cloneCommand(executor.runs[index])
	}
	return result
}

func cloneCommand(command runner.Command) runner.Command {
	command.Arguments = slices.Clone(command.Arguments)
	command.Environment = slices.Clone(command.Environment)
	return command
}

type fakeProcess struct {
	done chan struct{}
	once sync.Once

	mu             sync.Mutex
	terminateCalls int
	killCalls      int
	waitGroupCalls int
	err            error
	terminateErr   error
	waitGroupErr   error
}

type uncertainStartLauncher struct {
	started  chan struct{}
	release  chan struct{}
	instance *recordingRuntimeInstance
}

func (launcher *uncertainStartLauncher) Start(context.Context, managedherder.Activation) (runtimeInstance, error) {
	close(launcher.started)
	<-launcher.release
	return launcher.instance, errors.New("start failed with uncertain cleanup")
}

type recordingRuntimeInstance struct {
	mu    sync.Mutex
	stops int
}

type fixedLauncher struct {
	instance runtimeInstance
}

func (launcher *fixedLauncher) Start(context.Context, managedherder.Activation) (runtimeInstance, error) {
	return launcher.instance, nil
}

type blockingStopInstance struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (instance *blockingStopInstance) Stop(ctx context.Context) error {
	instance.once.Do(func() { close(instance.started) })
	select {
	case <-instance.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (instance *recordingRuntimeInstance) Stop(context.Context) error {
	instance.mu.Lock()
	defer instance.mu.Unlock()
	instance.stops++
	return nil
}

func (instance *recordingRuntimeInstance) stopCalls() int {
	instance.mu.Lock()
	defer instance.mu.Unlock()
	return instance.stops
}

func newFakeProcess() *fakeProcess { return &fakeProcess{done: make(chan struct{})} }

func (process *fakeProcess) Done() <-chan struct{} { return process.done }

func (process *fakeProcess) Err() error {
	process.mu.Lock()
	defer process.mu.Unlock()
	return process.err
}

func (process *fakeProcess) Terminate() error {
	process.mu.Lock()
	process.terminateCalls++
	err := process.terminateErr
	process.mu.Unlock()
	if err != nil {
		return err
	}
	process.once.Do(func() { close(process.done) })
	return nil
}

func (process *fakeProcess) Kill() error {
	process.mu.Lock()
	process.killCalls++
	process.mu.Unlock()
	process.once.Do(func() { close(process.done) })
	return nil
}

func (process *fakeProcess) WaitForProcessGroupExit(time.Duration) error {
	process.mu.Lock()
	defer process.mu.Unlock()
	process.waitGroupCalls++
	return process.waitGroupErr
}

func (process *fakeProcess) calls() (int, int) {
	process.mu.Lock()
	defer process.mu.Unlock()
	return process.terminateCalls, process.killCalls
}

func (process *fakeProcess) setTerminateError(err error) {
	process.mu.Lock()
	defer process.mu.Unlock()
	process.terminateErr = err
}

func (process *fakeProcess) setWaitGroupError(err error) {
	process.mu.Lock()
	defer process.mu.Unlock()
	process.waitGroupErr = err
}

func (process *fakeProcess) exit(err error) {
	process.mu.Lock()
	process.err = err
	process.mu.Unlock()
	process.once.Do(func() { close(process.done) })
}

func newTestControllerWithLauncher(t *testing.T, config Config, selected launcher) *SlotController {
	t.Helper()
	lock, err := acquireSlotLifecycleLock(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Errorf("release test slot lock: %v", err)
		}
	})
	return &SlotController{config: config, launcher: selected, slotLock: lock}
}

func releaseControllerSlotLockForTest(t *testing.T, controller *SlotController) {
	t.Helper()
	controller.mu.Lock()
	lock := controller.slotLock
	controller.slotLock = nil
	controller.mu.Unlock()
	if lock == nil {
		t.Fatal("test controller has no slot lock to release")
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("release test controller slot lock: %v", err)
	}
}

func TestNativeControllerJoinsExactStartAndStopsProcessGroup(t *testing.T) {
	config := nativeConfigForTest(t)
	process := newFakeProcess()
	started := make(chan struct{})
	executor := &fakeExecutor{lookPath: config.Native.Executable}
	executor.start = func(context.Context, runner.Command) (runner.Process, error) {
		select {
		case <-started:
		default:
			close(started)
		}
		return process, nil
	}
	ready := make(chan struct{})
	probe := &fakeProbe{gate: ready}
	controller, err := NewSlotController(config, executor, probe)
	if err != nil {
		t.Fatal(err)
	}
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)

	errorsOut := make(chan error, 2)
	go func() { errorsOut <- controller.Start(context.Background(), activation) }()
	<-started
	go func() { errorsOut <- controller.Start(context.Background(), activation) }()
	close(ready)
	for range 2 {
		if err := <-errorsOut; err != nil {
			t.Fatalf("Start() error = %v", err)
		}
	}
	if commands := executor.startCommands(); len(commands) != 1 {
		t.Fatalf("native Start commands = %d, want 1", len(commands))
	} else {
		command := commands[0]
		if command.Path != config.Native.Executable || !reflect.DeepEqual(command.Arguments, config.Native.Arguments) || command.Directory != config.Workspace {
			t.Fatalf("native command = %#v", command)
		}
		if slices.Contains(command.Arguments, "/bin/sh") || slices.Contains(command.Arguments, "sh") {
			t.Fatalf("native command used a shell: %#v", command.Arguments)
		}
		environment := environmentMap(t, command.Environment)
		if environment["KAGENT_CONFIG_JSON"] != string(activation.ConfigJSON) || environment["KAGENT_AGENT_CARD_JSON"] != string(activation.AgentCardJSON) {
			t.Fatal("native command did not receive the exact declarative environment")
		}
		if environment["YOUROWN_CHAT_MANAGED_SLOT_ID"] != config.SlotID || environment["YOUROWN_CHAT_MANAGED_GENERATION"] != "7" {
			t.Fatalf("native slot fencing environment = %#v", environment)
		}
		if !readinessTokenPattern.MatchString(environment[readinessEnvName]) {
			t.Fatal("native command did not receive a valid readiness nonce")
		}
		if _, exposed := environment[transportEnvName]; exposed {
			t.Fatal("legacy native command received the kagent-only transport token environment")
		}
		if environment["CODEX_HOME"] != config.Native.ProviderHome {
			t.Fatal("Codex child did not receive its exact private provider home")
		}
		if environment["CODEX_BIN"] != config.Native.ProviderExecutable {
			t.Fatal("Codex child did not receive its exact owner-approved executable")
		}
		if _, exposed := environment["CLAUDE_CONFIG_DIR"]; exposed {
			t.Fatal("Codex child received the unrelated Claude authentication home")
		}
		if _, exposed := environment["CLAUDE_BIN"]; exposed {
			t.Fatal("Codex child received the unrelated Claude executable")
		}
		for name := range environment {
			if strings.HasPrefix(name, "AGENT_HOST_") || strings.HasPrefix(name, "BRIDGE_") {
				t.Fatalf("native managed runtime inherited BYD variable %q", name)
			}
		}
	}
	if calls := probe.calls(); len(calls) < 1 || len(calls) > 2 || calls[0].Endpoint != config.Native.ReadinessURL || !readinessTokenPattern.MatchString(calls[0].ReadinessToken) || calls[0].TransportToken != calls[0].ReadinessToken || (len(calls) == 2 && calls[1] != calls[0]) {
		t.Fatalf("readiness calls = %#v", calls)
	} else if environmentMap(t, executor.startCommands()[0].Environment)[readinessEnvName] != calls[0].ReadinessToken {
		t.Fatal("native readiness probe was not fenced to the child nonce")
	}

	if err := controller.Stop(context.Background(), activation); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := controller.Stop(context.Background(), activation); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
	if terminate, kill := process.calls(); terminate != 1 || kill != 1 {
		t.Fatalf("process Terminate/Kill calls = %d/%d, want 1/1", terminate, kill)
	}
}

func TestNativeKagentCodexPreparedABIUsesOnlyOwnerBoundValues(t *testing.T) {
	config := kagentNativeConfigForTest(t)
	t.Setenv("OPENAI_API_KEY", "ambient-secret-must-not-pass")
	t.Setenv("CODEX_ACCESS_TOKEN", "ambient-token-must-not-pass")
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), ".codex"))
	t.Setenv(readinessEnvName, "ambient-readiness-must-not-pass")
	t.Setenv(transportEnvName, "ambient-transport-must-not-pass")
	activation := captureActivationWithContract(
		t, materialize.ProviderCodex, managedruntimecontract.KagentCodexV1,
		testActorUID, testImage, validKagentCodexConfigJSON(), 0, 0,
	)
	arguments, err := nativeArguments(config, activation)
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.TrimPrefix(activation.Digest(), "sha256:")
	dataDirectory := filepath.Join(config.SlotDirectory, "activations", activation.ActorUID, digest)
	wantArguments := []string{
		"--mode=external-host",
		"--data-dir=" + dataDirectory,
		"--workspace=" + config.Workspace,
		"--skill-repository-prefix=registry.example/coding-agent/skills/",
		"--codex-home=" + config.Native.ProviderHome,
		"--port=18081",
		"--codex-bin=" + config.Native.ProviderExecutable,
	}
	if !reflect.DeepEqual(arguments, wantArguments) {
		t.Fatalf("kagent Codex arguments = %#v", arguments)
	}
	dataInfo, err := os.Lstat(dataDirectory)
	if err != nil || !dataInfo.IsDir() || dataInfo.Mode().Perm()&0o077 != 0 {
		t.Fatalf("activation-private data directory = %v, %v", dataInfo, err)
	}
	marker := filepath.Join(config.Native.ProviderHome, kagentCodexHomeMarker)
	markerInfo, err := os.Lstat(marker)
	if err != nil || !markerInfo.Mode().IsRegular() || markerInfo.Mode().Perm() != 0o600 || markerInfo.Size() != 0 {
		t.Fatalf("provider-home marker = %v, %v", markerInfo, err)
	}
	tokens := nativeLaunchTokens{readiness: strings.Repeat("a", 64), transport: strings.Repeat("b", 64)}
	environmentValues, err := nativeEnvironment(config, activation, tokens)
	if err != nil {
		t.Fatal(err)
	}
	environment := environmentMap(t, environmentValues)
	if environment["KAGENT_CONFIG_JSON"] != string(activation.ConfigJSON) || environment["KAGENT_AGENT_CARD_JSON"] != string(activation.AgentCardJSON) ||
		!readinessTokenPattern.MatchString(environment[readinessEnvName]) || !readinessTokenPattern.MatchString(environment[transportEnvName]) {
		t.Fatal("kagent Codex declarative environment is incomplete")
	}
	for _, forbidden := range []string{"OPENAI_API_KEY", "CODEX_ACCESS_TOKEN", "CODEX_HOME", "CODEX_BIN", "CLAUDE_CONFIG_DIR", "CLAUDE_BIN"} {
		if _, exists := environment[forbidden]; exists {
			t.Fatalf("kagent Codex inherited forbidden environment %q", forbidden)
		}
	}
	if environment[readinessEnvName] != tokens.readiness || environment[transportEnvName] != tokens.transport || environment[readinessEnvName] == environment[transportEnvName] {
		t.Fatal("kagent Codex launch tokens are missing or not domain-separated")
	}
}

func TestKagentExternalNativeRequiresExplicitHostReadConsent(t *testing.T) {
	config := kagentNativeConfigForTest(t)
	config.Native.HostFilesystemAccess = ""
	if _, err := NewSlotController(config, &fakeExecutor{lookPath: config.Native.Executable}, &fakeProbe{}); err == nil || !strings.Contains(err.Error(), "explicit local-owner host-read consent") {
		t.Fatalf("NewSlotController() without host-read consent error = %v", err)
	}
}

func TestNativeLaunchTokensSeparateKagentDomainsAndPreserveLegacyABI(t *testing.T) {
	for range 64 {
		tokens, err := newNativeLaunchTokens(managedruntimecontract.KagentCodexV1)
		if err != nil {
			t.Fatal(err)
		}
		if !readinessTokenPattern.MatchString(tokens.readiness) || !readinessTokenPattern.MatchString(tokens.transport) {
			t.Fatal("kagent Codex launch tokens are malformed")
		}
		if tokens.readiness == tokens.transport {
			t.Fatal("kagent Codex readiness and transport tokens were equal")
		}
	}
	legacy, err := newNativeLaunchTokens(managedruntimecontract.ClientLocalV2)
	if err != nil {
		t.Fatal(err)
	}
	if !readinessTokenPattern.MatchString(legacy.readiness) || legacy.transport != legacy.readiness {
		t.Fatal("legacy native launch did not preserve its single-token ABI")
	}
}

func TestNativeLaunchTokenSeparationRetriesCollisionsAndFailsClosed(t *testing.T) {
	readiness := strings.Repeat("a", 64)
	transport := strings.Repeat("b", 64)
	transportCalls := 0
	tokens, err := newNativeLaunchTokensWithGenerators(
		managedruntimecontract.KagentCodexV1,
		func() (string, error) { return readiness, nil },
		func() (string, error) {
			transportCalls++
			if transportCalls == 1 {
				return readiness, nil
			}
			return transport, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if transportCalls != 2 || tokens.readiness != readiness || tokens.transport != transport {
		t.Fatalf("collision retry used %d transport generations, want 2", transportCalls)
	}
	if _, err := newNativeLaunchTokensWithGenerators(
		managedruntimecontract.KagentCodexV1,
		func() (string, error) { return readiness, nil },
		func() (string, error) { return readiness, nil },
	); err == nil {
		t.Fatal("persistent readiness/transport collision did not fail closed")
	}
}

func TestNativeKagentCodexEnvironmentRejectsEqualLaunchTokens(t *testing.T) {
	config := kagentNativeConfigForTest(t)
	activation := captureActivationWithContract(
		t, materialize.ProviderCodex, managedruntimecontract.KagentCodexV1,
		testActorUID, testImage, validKagentCodexConfigJSON(), 0, 0,
	)
	equal := strings.Repeat("a", 64)
	if _, err := nativeEnvironment(config, activation, nativeLaunchTokens{readiness: equal, transport: equal}); err == nil {
		t.Fatal("kagent Codex environment accepted equal readiness and transport tokens")
	}
}

func TestNativeKagentCodexLaunchesOwnerPinnedAdapterAndWaitsForReadiness(t *testing.T) {
	if err := validateKagentCodexPlatform(runtime.GOOS); err != nil {
		t.Skipf("kagent Codex native launch is unavailable on %s", runtime.GOOS)
	}
	config := kagentNativeConfigForTest(t)
	process := newFakeProcess()
	executor := &fakeExecutor{lookPath: config.Native.Executable, start: func(context.Context, runner.Command) (runner.Process, error) {
		return process, nil
	}}
	probe := &fakeProbe{}
	controller, err := NewSlotController(config, executor, probe)
	if err != nil {
		t.Fatal(err)
	}
	activation := captureActivationWithContract(
		t, materialize.ProviderCodex, managedruntimecontract.KagentCodexV1,
		testActorUID, testImage, validKagentCodexConfigJSON(), 0, 0,
	)
	if err := controller.Start(context.Background(), activation); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	commands := executor.startCommands()
	if len(commands) != 1 {
		t.Fatalf("kagent Codex start commands = %d, want 1", len(commands))
	}
	command := commands[0]
	digest := strings.TrimPrefix(activation.Digest(), "sha256:")
	wantArguments := []string{
		"--mode=external-host",
		"--data-dir=" + filepath.Join(config.SlotDirectory, "activations", activation.ActorUID, digest),
		"--workspace=" + config.Workspace,
		"--skill-repository-prefix=registry.example/coding-agent/skills/",
		"--codex-home=" + config.Native.ProviderHome,
		"--port=18081",
		"--codex-bin=" + config.Native.ProviderExecutable,
	}
	if command.Path != config.Native.Executable || command.Directory != config.Workspace || !reflect.DeepEqual(command.Arguments, wantArguments) {
		t.Fatalf("kagent Codex owner-controlled command mismatch: path=%q directory=%q args=%#v", command.Path, command.Directory, command.Arguments)
	}
	environment := environmentMap(t, command.Environment)
	if environment[readinessEnvName] == environment[transportEnvName] || !readinessTokenPattern.MatchString(environment[readinessEnvName]) || !readinessTokenPattern.MatchString(environment[transportEnvName]) {
		t.Fatal("kagent Codex launch tokens are missing or not separated")
	}
	calls := probe.calls()
	if len(calls) != 1 || calls[0].TransportProtocol != managedtransport.ProtocolV2 || calls[0].ReadinessToken != environment[readinessEnvName] || calls[0].TransportToken != environment[transportEnvName] {
		t.Fatal("kagent Codex readiness did not use the exact transport-v2 launch identity")
	}
	for _, path := range []string{
		filepath.Join(config.SlotDirectory, "activations", activation.ActorUID, digest),
		filepath.Join(config.Native.ProviderHome, kagentCodexHomeMarker),
	} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("prepared launch path %q: %v", path, err)
		}
	}
	if err := controller.Stop(context.Background(), activation); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
}

func TestNativeKagentCodexFailedChildPreflightCannotCommitReadiness(t *testing.T) {
	if err := validateKagentCodexPlatform(runtime.GOOS); err != nil {
		t.Skipf("kagent Codex native launch is unavailable on %s", runtime.GOOS)
	}
	config := kagentNativeConfigForTest(t)
	process := newFakeProcess()
	executor := &fakeExecutor{lookPath: config.Native.Executable, start: func(context.Context, runner.Command) (runner.Process, error) {
		return process, nil
	}}
	controller, err := NewSlotController(config, executor, &fakeProbe{err: errors.New("adapter preflight did not bind readiness")})
	if err != nil {
		t.Fatal(err)
	}
	activation := captureActivationWithContract(
		t, materialize.ProviderCodex, managedruntimecontract.KagentCodexV1,
		testActorUID, testImage, validKagentCodexConfigJSON(), 0, 0,
	)
	if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "readiness failed") {
		t.Fatalf("Start() error = %v, want failed readiness", err)
	}
	if terminate, kill := process.calls(); terminate != 1 || kill != 1 {
		t.Fatalf("failed preflight process Terminate/Kill = %d/%d, want 1/1", terminate, kill)
	}
	controller.mu.Lock()
	active := controller.active
	controller.mu.Unlock()
	if active != nil {
		t.Fatal("failed kagent Codex child preflight committed an active runtime")
	}
}

func TestKagentCodexNativePlatformFailsClosedOnWindows(t *testing.T) {
	for _, supported := range []string{"darwin", "linux"} {
		if err := validateKagentCodexPlatform(supported); err != nil {
			t.Fatalf("validateKagentCodexPlatform(%q) = %v", supported, err)
		}
	}
	for _, unsupported := range []string{"windows", "freebsd", ""} {
		if err := validateKagentCodexPlatform(unsupported); !errors.Is(err, ErrKagentCodexPlatform) {
			t.Fatalf("validateKagentCodexPlatform(%q) = %v, want ErrKagentCodexPlatform", unsupported, err)
		}
	}
}

func TestNativeKagentCodexRejectsUntrustedProviderHomeMarker(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(*testing.T, string)
	}{
		{name: "symlink", prepare: func(t *testing.T, marker string) {
			target := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(target, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, marker); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "group readable", prepare: func(t *testing.T, marker string) {
			if err := os.WriteFile(marker, nil, 0o640); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "nonempty", prepare: func(t *testing.T, marker string) {
			if err := os.WriteFile(marker, []byte("not-a-credential"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := kagentNativeConfigForTest(t)
			test.prepare(t, filepath.Join(config.Native.ProviderHome, kagentCodexHomeMarker))
			if err := ensureKagentCodexHomeMarker(config.Native.ProviderHome); err == nil || !strings.Contains(err.Error(), "provider-home marker") {
				t.Fatalf("ensureKagentCodexHomeMarker() error = %v", err)
			}
		})
	}
}

func TestNativeKagentCodexDataDirectoryIsAssignmentSpecific(t *testing.T) {
	config := kagentNativeConfigForTest(t)
	first := captureActivationWithContract(
		t, materialize.ProviderCodex, managedruntimecontract.KagentCodexV1,
		testActorUID, testImage, validKagentCodexConfigJSON(), 0, 0,
	)
	secondActorUID := "33333333-3333-4333-8333-333333333333"
	second := captureActivationWithContract(
		t, materialize.ProviderCodex, managedruntimecontract.KagentCodexV1,
		secondActorUID, testImage, validKagentCodexConfigJSON(), 0, 0,
	)
	firstArguments, err := nativeArguments(config, first)
	if err != nil {
		t.Fatal(err)
	}
	secondArguments, err := nativeArguments(config, second)
	if err != nil {
		t.Fatal(err)
	}
	if firstArguments[1] == secondArguments[1] || !strings.Contains(firstArguments[1], testActorUID) || !strings.Contains(secondArguments[1], secondActorUID) {
		t.Fatalf("assignment data arguments = %q / %q", firstArguments[1], secondArguments[1])
	}
}

func TestNativeKagentCodexRejectsSharedProviderHome(t *testing.T) {
	config := nativeConfigForTest(t)
	config.RuntimeContract = managedruntimecontract.KagentCodexV1
	config.Native.Arguments = nil
	if _, err := NewSlotController(config, &fakeExecutor{lookPath: config.Native.Executable}, &fakeProbe{}); err == nil || !strings.Contains(err.Error(), "dedicated per-slot provider home") {
		t.Fatalf("NewSlotController(shared provider home) error = %v", err)
	}
}

func TestNativeKagentCodexRejectsIPv6LoopbackReadinessWithoutChangingLegacy(t *testing.T) {
	kagentConfig := kagentNativeConfigForTest(t)
	kagentConfig.Native.ReadinessURL = "http://[::1]:18081/readyz"
	if _, err := canonicalConfig(kagentConfig); err == nil || !strings.Contains(err.Error(), "literal 127.0.0.1") {
		t.Fatalf("canonicalConfig(kagent ::1 readiness) error = %v", err)
	}

	legacyConfig := nativeConfigForTest(t)
	legacyConfig.Native.ReadinessURL = "http://[::1]:18081/readyz"
	if _, err := canonicalConfig(legacyConfig); err != nil {
		t.Fatalf("canonicalConfig(legacy ::1 readiness) = %v", err)
	}
}

func TestNativeControllerRejectsUnsupportedOrUnenforceableActivation(t *testing.T) {
	config := nativeConfigForTest(t)
	executor := &fakeExecutor{lookPath: config.Native.Executable, start: func(context.Context, runner.Command) (runner.Process, error) {
		return newFakeProcess(), nil
	}}
	controller, err := NewSlotController(config, executor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}

	unsupported := []struct {
		name   string
		config string
	}{
		{name: "MCP grant", config: configWithRootSuffix(`,"mcpGrants":[{"id":"mcp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","tools":["read"]}]`)},
		{name: "skill", config: configWithRootSuffix(`,"skills":[{"name":"review","source":{"oci":"registry.example/skill@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}]`)},
		{name: "plugin", config: configWithRootSuffix(`,"plugins":[{"source":{"oci":"registry.example/plugin@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}]`)},
		{name: "shared agent", config: configWithRootSuffix(`,"sharedAgents":[{"name":"child","description":"child","agent":{"templateName":"child","model":{"provider":"OpenAI","name":"gpt-5"}}}]`)},
	}
	for _, test := range unsupported {
		t.Run(test.name, func(t *testing.T) {
			activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, []byte(test.config), 0, 0)
			if err := controller.Start(context.Background(), activation); !errors.Is(err, ErrUnsupportedInput) {
				t.Fatalf("Start() error = %v, want ErrUnsupportedInput", err)
			}
		})
	}

	limited := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 1, 1024)
	if err := controller.Start(context.Background(), limited); err == nil || !strings.Contains(err.Error(), "cannot enforce") {
		t.Fatalf("native resource error = %v", err)
	}
	otherImage := captureActivation(t, materialize.ProviderCodex, testActorUID, "registry.example/other@sha256:"+strings.Repeat("c", 64), validConfigJSON(materialize.ProviderCodex), 0, 0)
	if err := controller.Start(context.Background(), otherImage); err == nil || !strings.Contains(err.Error(), "no approved native mapping") {
		t.Fatalf("native image mapping error = %v", err)
	}
	if len(executor.startCommands()) != 0 {
		t.Fatal("native executor was called for rejected activation")
	}
}

func TestKagentExternalRuntimeConfigAcceptsOnlyOwnerImageRepositorySkills(t *testing.T) {
	for _, test := range []struct {
		name     string
		runtime  materialize.Provider
		contract managedruntimecontract.Contract
		base     string
	}{
		{name: "codex", runtime: materialize.ProviderCodex, contract: managedruntimecontract.KagentCodexV1, base: string(validKagentCodexConfigJSON())},
		{name: "claude", runtime: materialize.ProviderClaude, contract: managedruntimecontract.KagentClaudeV1, base: string(validKagentClaudeConfigJSON())},
	} {
		t.Run(test.name, func(t *testing.T) {
			pinned := strings.Replace(test.base, `}}}`, `},"skills":[{"name":"review","source":{"oci":"registry.example/coding-agent/skills/review@sha256:`+strings.Repeat("a", 64)+`"}}]}}`, 1)
			prefix := "registry.example/coding-agent/skills/"
			if err := validateRuntimeConfig([]byte(pinned), test.runtime, test.contract, prefix); err != nil {
				t.Fatalf("validateRuntimeConfig() error = %v", err)
			}
			foreign := strings.Replace(pinned, "registry.example/coding-agent/skills", "registry.example/sibling/skills", 1)
			if err := validateRuntimeConfig([]byte(foreign), test.runtime, test.contract, prefix); err == nil || !strings.Contains(err.Error(), "not allowed") {
				t.Fatalf("foreign repository error = %v", err)
			}
		})
	}
}

func TestNativeReadinessFailureCleansUpProcess(t *testing.T) {
	config := nativeConfigForTest(t)
	process := newFakeProcess()
	executor := &fakeExecutor{lookPath: config.Native.Executable, start: func(context.Context, runner.Command) (runner.Process, error) {
		return process, nil
	}}
	controller, err := NewSlotController(config, executor, &fakeProbe{err: errors.New("not ready")})
	if err != nil {
		t.Fatal(err)
	}
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "readiness failed") {
		t.Fatalf("Start() error = %v", err)
	}
	if terminate, _ := process.calls(); terminate != 1 {
		t.Fatalf("Terminate calls = %d, want 1", terminate)
	}
	if err := controller.Stop(context.Background(), activation); err != nil {
		t.Fatalf("Stop() after failed Start = %v", err)
	}
}

func TestNativeExactRetryRechecksNonceReadiness(t *testing.T) {
	config := nativeConfigForTest(t)
	process := newFakeProcess()
	executor := &fakeExecutor{lookPath: config.Native.Executable, start: func(context.Context, runner.Command) (runner.Process, error) {
		return process, nil
	}}
	probe := &fakeProbe{}
	controller, err := NewSlotController(config, executor, probe)
	if err != nil {
		t.Fatal(err)
	}
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	if err := controller.Start(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
	probe.setError(errors.New("listener unavailable"))
	if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "readiness recheck") {
		t.Fatalf("exact native retry = %v", err)
	}
	if calls := probe.calls(); len(calls) != 2 || calls[0] != calls[1] {
		t.Fatalf("native readiness checks = %#v", calls)
	}
	if err := controller.Stop(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
}

func TestNativeSpontaneousLeaderExitImmediatelyCleansGroupAndAllowsExactRecovery(t *testing.T) {
	config := nativeConfigForTest(t)
	first := newFakeProcess()
	second := newFakeProcess()
	processes := []*fakeProcess{first, second}
	executor := &fakeExecutor{lookPath: config.Native.Executable}
	executor.start = func(context.Context, runner.Command) (runner.Process, error) {
		if len(processes) == 0 {
			return nil, errors.New("unexpected third process")
		}
		process := processes[0]
		processes = processes[1:]
		return process, nil
	}
	controller, err := NewSlotController(config, executor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	if err := controller.Start(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
	first.exit(errors.New("leader exited"))
	deadline := time.Now().Add(time.Second)
	for {
		controller.mu.Lock()
		uncertain := controller.active != nil && controller.active.stopErr != nil
		controller.mu.Unlock()
		if uncertain {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("controller did not terminalize the exited native activation")
		}
		time.Sleep(time.Millisecond)
	}
	if terminate, kill := first.calls(); terminate != 1 || kill != 1 {
		t.Fatalf("spontaneous exit cleanup calls = %d/%d, want 1/1", terminate, kill)
	}
	if err := controller.Start(context.Background(), activation); err != nil {
		t.Fatalf("exact recovery Start() = %v", err)
	}
	if commands := executor.startCommands(); len(commands) != 2 {
		t.Fatalf("native process starts = %d, want 2", len(commands))
	}
	if err := controller.Drain(context.Background()); err != nil {
		t.Fatalf("Drain() = %v", err)
	}
}

func TestNativeRejectsWritableFilesystemBoundary(t *testing.T) {
	config := nativeConfigForTest(t)
	if err := os.Chmod(config.Workspace, 0o770); err != nil {
		t.Fatal(err)
	}
	executor := &fakeExecutor{lookPath: config.Native.Executable, start: func(context.Context, runner.Command) (runner.Process, error) {
		return newFakeProcess(), nil
	}}
	controller, err := NewSlotController(config, executor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "writable by group") {
		t.Fatalf("writable workspace error = %v", err)
	}
	if len(executor.startCommands()) != 0 {
		t.Fatal("writable workspace reached native process start")
	}
}

func TestNativeRequiresOwnerPinnedProviderPolicy(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "provider executable", mutate: func(config *Config) { config.Native.ProviderExecutable = "" }},
		{name: "provider home", mutate: func(config *Config) { config.Native.ProviderHome = "" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := nativeConfigForTest(t)
			test.mutate(&config)
			executor := &fakeExecutor{lookPath: config.Native.Executable}
			if _, err := NewSlotController(config, executor, &fakeProbe{}); err == nil || !strings.Contains(err.Error(), test.name) {
				t.Fatalf("NewSlotController() error = %v", err)
			}
		})
	}
}

func TestNativeRejectsUnsafeProviderFilesystemBeforeProcessStart(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, *Config)
	}{
		{name: "writable provider home", mutate: func(t *testing.T, config *Config) {
			if err := os.Chmod(config.Native.ProviderHome, 0o770); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "provider home overlaps workspace", mutate: func(_ *testing.T, config *Config) {
			config.Native.ProviderHome = config.Workspace
		}},
		{name: "writable provider executable", mutate: func(t *testing.T, config *Config) {
			if err := os.Chmod(config.Native.ProviderExecutable, 0o777); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := nativeConfigForTest(t)
			test.mutate(t, &config)
			executor := &fakeExecutor{
				lookPath: config.Native.Executable,
				start: func(context.Context, runner.Command) (runner.Process, error) {
					return newFakeProcess(), nil
				},
			}
			controller, err := NewSlotController(config, executor, &fakeProbe{})
			if err != nil {
				t.Fatal(err)
			}
			activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
			if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "provider") {
				t.Fatalf("Start() error = %v", err)
			}
			if len(executor.startCommands()) != 0 {
				t.Fatal("unsafe provider policy reached native process start")
			}
			if err := controller.Drain(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNativeRejectsExecutablesInsideAgentWritableBoundaries(t *testing.T) {
	for _, executable := range []string{"runtime", "provider"} {
		for _, boundary := range []string{"slot", "workspace", "provider-home"} {
			t.Run(executable+"-inside-"+boundary, func(t *testing.T) {
				config := nativeConfigForTest(t)
				root := map[string]string{
					"slot": config.SlotDirectory, "workspace": config.Workspace, "provider-home": config.Native.ProviderHome,
				}[boundary]
				path := filepath.Join(root, executable+"-executable")
				if err := os.WriteFile(path, []byte("agent-writable executable"), 0o700); err != nil {
					t.Fatal(err)
				}
				if executable == "runtime" {
					config.Native.Executable = path
				} else {
					config.Native.ProviderExecutable = path
				}
				executor := &fakeExecutor{
					lookPath: config.Native.Executable,
					start: func(context.Context, runner.Command) (runner.Process, error) {
						return newFakeProcess(), nil
					},
				}
				controller, err := NewSlotController(config, executor, &fakeProbe{})
				if err != nil {
					t.Fatal(err)
				}
				activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
				if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "outside writable") {
					t.Fatalf("Start() error = %v", err)
				}
				if len(executor.startCommands()) != 0 {
					t.Fatal("agent-writable executable reached native process start")
				}
				if err := controller.Drain(context.Background()); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestNativeClaudeReceivesOnlyClaudeAuthenticationHome(t *testing.T) {
	config := nativeConfigForTest(t)
	config.Runtime = materialize.ProviderClaude
	process := newFakeProcess()
	executor := &fakeExecutor{lookPath: config.Native.Executable, start: func(context.Context, runner.Command) (runner.Process, error) {
		return process, nil
	}}
	controller, err := NewSlotController(config, executor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	activation := captureActivation(t, materialize.ProviderClaude, testActorUID, testImage, validConfigJSON(materialize.ProviderClaude), 0, 0)
	if err := controller.Start(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
	environment := environmentMap(t, executor.startCommands()[0].Environment)
	if environment["CLAUDE_CONFIG_DIR"] != config.Native.ProviderHome {
		t.Fatal("Claude child did not receive its exact private provider home")
	}
	if environment["CLAUDE_BIN"] != config.Native.ProviderExecutable {
		t.Fatal("Claude child did not receive its exact owner-approved executable")
	}
	if _, exposed := environment["CODEX_HOME"]; exposed {
		t.Fatal("Claude child received the unrelated Codex authentication home")
	}
	if _, exposed := environment["CODEX_BIN"]; exposed {
		t.Fatal("Claude child received the unrelated Codex executable")
	}
	if err := controller.Stop(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
}

func TestNativeRejectsWritableNonStickyParent(t *testing.T) {
	config := nativeConfigForTest(t)
	parent := filepath.Dir(config.SlotDirectory)
	if err := os.Chmod(parent, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	executor := &fakeExecutor{lookPath: config.Native.Executable, start: func(context.Context, runner.Command) (runner.Process, error) {
		return newFakeProcess(), nil
	}}
	if _, err := NewSlotController(config, executor, &fakeProbe{}); err == nil || !strings.Contains(err.Error(), "parent directory") {
		t.Fatalf("writable parent error = %v", err)
	}
	if len(executor.startCommands()) != 0 {
		t.Fatal("writable parent reached native process start")
	}
}

func TestNativeRejectsWorkspaceAndPrivateSlotOverlap(t *testing.T) {
	tests := []struct {
		name      string
		workspace func(*testing.T, Config) string
	}{
		{name: "equal", workspace: func(_ *testing.T, config Config) string { return config.SlotDirectory }},
		{name: "workspace contains slot", workspace: func(_ *testing.T, config Config) string { return filepath.Dir(config.SlotDirectory) }},
		{name: "slot contains workspace", workspace: func(t *testing.T, config Config) string {
			path := filepath.Join(config.SlotDirectory, "workspace")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			return path
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := nativeConfigForTest(t)
			config.Workspace = test.workspace(t, config)
			executor := &fakeExecutor{lookPath: config.Native.Executable, start: func(context.Context, runner.Command) (runner.Process, error) {
				return newFakeProcess(), nil
			}}
			controller, err := NewSlotController(config, executor, &fakeProbe{})
			if err != nil {
				t.Fatal(err)
			}
			activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
			if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "must not overlap") {
				t.Fatalf("overlap error = %v", err)
			}
			if len(executor.startCommands()) != 0 {
				t.Fatal("overlapping workspace reached native process start")
			}
		})
	}
}

func TestControllerFencesDifferentActivation(t *testing.T) {
	config := nativeConfigForTest(t)
	process := newFakeProcess()
	executor := &fakeExecutor{lookPath: config.Native.Executable, start: func(context.Context, runner.Command) (runner.Process, error) {
		return process, nil
	}}
	controller, _ := NewSlotController(config, executor, &fakeProbe{})
	first := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	second := captureActivation(t, materialize.ProviderCodex, "33333333-3333-4333-8333-333333333333", testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	if err := controller.Start(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	if err := controller.Start(context.Background(), second); !errors.Is(err, ErrSlotBusy) {
		t.Fatalf("different Start error = %v, want ErrSlotBusy", err)
	}
	if err := controller.Stop(context.Background(), second); !errors.Is(err, ErrActivation) {
		t.Fatalf("different Stop error = %v, want ErrActivation", err)
	}
	if terminate, _ := process.calls(); terminate != 0 {
		t.Fatalf("wrong activation terminated process %d times", terminate)
	}
	if err := controller.Stop(context.Background(), first); err != nil {
		t.Fatal(err)
	}
}

func TestControllerDoesNotReportAnUncertainFailedStopAsRunning(t *testing.T) {
	config := nativeConfigForTest(t)
	process := newFakeProcess()
	executor := &fakeExecutor{lookPath: config.Native.Executable, start: func(context.Context, runner.Command) (runner.Process, error) {
		return process, nil
	}}
	controller, _ := NewSlotController(config, executor, &fakeProbe{})
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	if err := controller.Start(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
	process.setTerminateError(errors.New("uncertain termination"))
	process.setWaitGroupError(errors.New("process group remains observable"))
	if err := controller.Stop(context.Background(), activation); err == nil {
		t.Fatal("Stop() unexpectedly succeeded")
	}
	if err := controller.Start(context.Background(), activation); !errors.Is(err, ErrLifecycleUnknown) {
		t.Fatalf("Start() after uncertain Stop = %v, want ErrLifecycleUnknown", err)
	}
	process.setTerminateError(nil)
	process.setWaitGroupError(nil)
	if err := controller.Stop(context.Background(), activation); err != nil {
		t.Fatalf("retried Stop() error = %v", err)
	}
}

func TestStopJoiningFailedStartCleansItsUncertainInstance(t *testing.T) {
	config, err := canonicalConfig(nativeConfigForTest(t))
	if err != nil {
		t.Fatal(err)
	}
	instance := &recordingRuntimeInstance{}
	launcher := &uncertainStartLauncher{started: make(chan struct{}), release: make(chan struct{}), instance: instance}
	controller := newTestControllerWithLauncher(t, config, launcher)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	startResult := make(chan error, 1)
	stopResult := make(chan error, 1)
	go func() { startResult <- controller.Start(context.Background(), activation) }()
	<-launcher.started
	go func() { stopResult <- controller.Stop(context.Background(), activation) }()
	close(launcher.release)
	if err := <-startResult; err == nil {
		t.Fatal("Start() unexpectedly succeeded")
	}
	if err := <-stopResult; err != nil {
		t.Fatalf("joining Stop() error = %v", err)
	}
	if calls := instance.stopCalls(); calls != 1 {
		t.Fatalf("uncertain instance Stop calls = %d, want 1", calls)
	}
	controller.mu.Lock()
	active := controller.active
	controller.mu.Unlock()
	if active != nil {
		t.Fatal("uncertain instance remained active after joining Stop")
	}
}

func TestDrainPermanentlyFencesConcurrentAndFutureStarts(t *testing.T) {
	config, err := canonicalConfig(nativeConfigForTest(t))
	if err != nil {
		t.Fatal(err)
	}
	instance := &blockingStopInstance{started: make(chan struct{}), release: make(chan struct{})}
	controller := newTestControllerWithLauncher(t, config, &fixedLauncher{instance: instance})
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	if err := controller.Start(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
	drainResult := make(chan error, 1)
	go func() { drainResult <- controller.Drain(context.Background()) }()
	<-instance.started
	if err := controller.Start(context.Background(), activation); !errors.Is(err, ErrControllerDraining) {
		t.Fatalf("concurrent Start during Drain = %v, want ErrControllerDraining", err)
	}
	close(instance.release)
	if err := <-drainResult; err != nil {
		t.Fatalf("Drain() = %v", err)
	}
	if err := controller.Start(context.Background(), activation); !errors.Is(err, ErrControllerDraining) {
		t.Fatalf("Start after Drain = %v, want ErrControllerDraining", err)
	}
}

func TestDrainQuarantinesSlotWhenNativeProcessGroupExitCannotBeProven(t *testing.T) {
	config := nativeConfigForTest(t)
	process := newFakeProcess()
	executor := &fakeExecutor{lookPath: config.Native.Executable, start: func(context.Context, runner.Command) (runner.Process, error) {
		return process, nil
	}}
	controller, err := NewSlotController(config, executor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		controller.mu.Lock()
		lock := controller.slotLock
		controller.slotLock = nil
		controller.mu.Unlock()
		if lock != nil {
			_ = lock.Release()
		}
	})
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	if err := controller.Start(t.Context(), activation); err != nil {
		t.Fatal(err)
	}
	process.setWaitGroupError(errors.New("descendant group still exists"))
	if err := controller.Drain(t.Context()); !errors.Is(err, ErrNativeProcessGroupUncertain) {
		t.Fatalf("Drain() = %v, want ErrNativeProcessGroupUncertain", err)
	}
	if next, err := NewSlotController(config, executor, &fakeProbe{}); !errors.Is(err, managedslotlock.ErrQuarantined) {
		if next != nil {
			_ = next.Drain(t.Context())
		}
		t.Fatalf("controller after uncertain Drain = %v, want ErrQuarantined", err)
	}
}

func TestSlotLockSpansOrdinaryStopAndIdleDrainReleasesIt(t *testing.T) {
	config := nativeConfigForTest(t)
	executor := &fakeExecutor{lookPath: config.Native.Executable}
	first, err := NewSlotController(config, executor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	if err := first.Stop(context.Background(), activation); err != nil {
		t.Fatalf("idle Stop() = %v", err)
	}
	if _, err := NewSlotController(config, executor, &fakeProbe{}); !errors.Is(err, ErrSlotBusy) {
		t.Fatalf("second controller while first remains usable = %v, want ErrSlotBusy", err)
	}
	if err := first.Drain(context.Background()); err != nil {
		t.Fatalf("idle Drain() = %v", err)
	}
	if err := first.Start(context.Background(), activation); !errors.Is(err, ErrControllerDraining) {
		t.Fatalf("Start() after idle Drain = %v, want ErrControllerDraining", err)
	}
	third, err := NewSlotController(config, executor, &fakeProbe{})
	if err != nil {
		t.Fatalf("controller after Drain() = %v", err)
	}
	if err := third.Drain(context.Background()); err != nil {
		t.Fatalf("third Drain() = %v", err)
	}
}

func TestStartFailsClosedWithoutLocalSlotOwnership(t *testing.T) {
	config := nativeConfigForTest(t)
	executor := &fakeExecutor{lookPath: config.Native.Executable}
	controller, err := NewSlotController(config, executor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	releaseControllerSlotLockForTest(t, controller)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	if err := controller.Start(context.Background(), activation); !errors.Is(err, ErrLifecycleUnknown) {
		t.Fatalf("Start() without slot lock = %v, want ErrLifecycleUnknown", err)
	}
}

func TestNativeFreshTerminateRecoveryFailsClosedWithoutDurableProcessIdentity(t *testing.T) {
	config := nativeConfigForTest(t)
	executor := &fakeExecutor{lookPath: config.Native.Executable}
	controller, err := NewSlotController(config, executor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	termination := captureTerminationActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex))
	if err := controller.RecoverStop(context.Background(), termination); !errors.Is(err, ErrLifecycleUnknown) {
		t.Fatalf("native RecoverStop() = %v, want ErrLifecycleUnknown", err)
	}
	if len(executor.startCommands()) != 0 {
		t.Fatal("native recovery-stop started a replacement process")
	}
	if err := controller.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func nativeConfigForTest(t *testing.T) Config {
	t.Helper()
	slot, workspace := createSlot(t, testSlotID, true)
	executable := filepath.Join(filepath.Dir(slot), "client-local")
	if err := os.WriteFile(executable, []byte("fake executable"), 0o700); err != nil {
		t.Fatal(err)
	}
	providerExecutable := filepath.Join(filepath.Dir(slot), "codex-cli")
	if err := os.WriteFile(providerExecutable, []byte("fake provider executable"), 0o700); err != nil {
		t.Fatal(err)
	}
	providerHome := filepath.Join(filepath.Dir(slot), "provider-auth")
	if err := os.Mkdir(providerHome, 0o700); err != nil {
		t.Fatal(err)
	}
	return Config{
		SlotID: testSlotID, Generation: 7, Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative,
		SlotDirectory: slot, Workspace: workspace,
		Native: NativeConfig{
			Image: testImage, Executable: executable, ProviderExecutable: providerExecutable, ProviderHome: providerHome,
			Arguments:    []string{"managed-runtime", "serve", "--listen", "127.0.0.1:18081"},
			ReadinessURL: "http://127.0.0.1:18081/readyz", StopTimeout: time.Second,
		},
	}
}

func kagentNativeConfigForTest(t *testing.T) Config {
	t.Helper()
	config := nativeConfigForTest(t)
	providerRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	providerHome := filepath.Join(providerRoot, config.SlotID)
	if err := os.Mkdir(providerHome, 0o700); err != nil {
		t.Fatal(err)
	}
	config.RuntimeContract = managedruntimecontract.KagentCodexV1
	config.Native.ProviderHome = providerHome
	config.Native.Arguments = nil
	config.Native.HostFilesystemAccess = managedruntimepolicy.HostFilesystemAccessRead
	return config
}

func dockerConfigForTest(t *testing.T) Config {
	t.Helper()
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	slot, _ := createSlot(t, "codex-docker-0000", false)
	return Config{
		SlotID: "codex-docker-0000", Generation: 11, Runtime: materialize.ProviderCodex, Launcher: runner.ModeDocker,
		SlotDirectory: slot,
		Docker:        DockerConfig{Executable: "docker", Image: testImage, Network: "bridge", StopTimeout: time.Second},
	}
}

func createSlot(t *testing.T, slotID string, native bool) (string, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	slot := filepath.Join(root, slotID)
	if err := os.Mkdir(slot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace := ""
	if native {
		for _, child := range []string{"home", "codex", "claude"} {
			if err := os.Mkdir(filepath.Join(slot, child), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		workspace = filepath.Join(root, "workspace")
		if err := os.Mkdir(workspace, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return slot, workspace
}

func captureActivation(t *testing.T, runtime materialize.Provider, actorUID, image string, config []byte, cpu, memory int64) managedherder.Activation {
	return captureActivationWithContract(t, runtime, managedruntimecontract.ClientLocalV2, actorUID, image, config, cpu, memory)
}

func captureActivationWithContract(t *testing.T, runtime materialize.Provider, contract managedruntimecontract.Contract, actorUID, image string, config []byte, cpu, memory int64) managedherder.Activation {
	t.Helper()
	capture := &activationCapture{}
	service, err := managedherder.NewServiceWithContract(runtime, contract, capture)
	if err != nil {
		t.Fatal(err)
	}
	request := activationRunRequest(runtime, actorUID, image, config, cpu, memory)
	if _, err := service.Run(context.Background(), request); err != nil {
		t.Fatalf("capture activation through Herder: %v", err)
	}
	return capture.activation
}

func activationRunRequest(runtime materialize.Provider, actorUID, image string, config []byte, cpu, memory int64) *ateletpb.RunRequest {
	return &ateletpb.RunRequest{
		TargetAteomUid: testWorkerUID, Atespace: "team-a", ActorName: "agent-one", ActorUid: actorUID,
		ActorTemplateNamespace: "team-a", ActorTemplateName: "agent-template", CpuMilli: cpu, MemoryBytes: memory,
		Spec: &ateletpb.WorkloadSpec{Containers: []*ateletpb.Container{{
			Name: "kagent", Image: image,
			Env: []*ateletpb.EnvEntry{
				{Name: "KAGENT_CONFIG_JSON", Value: string(config)},
				{Name: "KAGENT_AGENT_CARD_JSON", Value: `{"name":"agent-card"}`},
			},
			Readyz: &ateletpb.Readyz{HttpGet: &ateletpb.HTTPGetAction{Path: "/readyz", Port: 8081}, TimeoutSeconds: 30},
		}}},
	}
}

func captureTerminationActivation(t *testing.T, runtime materialize.Provider, actorUID, image string, config []byte) managedherder.Activation {
	t.Helper()
	capture := &activationCapture{}
	service, err := managedherder.NewService(runtime, capture)
	if err != nil {
		t.Fatal(err)
	}
	run := activationRunRequest(runtime, actorUID, image, config, 0, 0)
	terminate := &ateletpb.TerminateRequest{
		TargetAteomUid: run.GetTargetAteomUid(), Atespace: run.GetAtespace(), ActorName: run.GetActorName(), ActorUid: run.GetActorUid(),
		ActorTemplateNamespace: run.GetActorTemplateNamespace(), ActorTemplateName: run.GetActorTemplateName(), Spec: run.GetSpec(),
	}
	if _, err := service.Terminate(context.Background(), terminate); err != nil {
		t.Fatalf("capture termination: %v", err)
	}
	return capture.activation
}

func validConfigJSON(runtime materialize.Provider) []byte {
	provider := "OpenAI"
	if runtime == materialize.ProviderClaude {
		return []byte(`{"version":"v2","runtime":"claude","root":{"templateName":"agent-template","model":{"provider":"Anthropic","name":"claude-sonnet"}}}`)
	}
	return []byte(fmt.Sprintf(`{"version":"v2","runtime":"%s","root":{"templateName":"agent-template","model":{"provider":"%s","name":"gpt-5","reasoningEffort":"max","serviceTier":"fast"}}}`, runtime, provider))
}

func validKagentCodexConfigJSON() []byte {
	return []byte(`{"version":"v2","runtime":"codex","root":{"templateName":"agent-template","instruction":"Stay scoped.","model":{"provider":"OpenAI","name":"gpt-5.6-sol","reasoningEffort":"ultra","serviceTier":"fast"}}}`)
}

func configWithRootSuffix(suffix string) string {
	return `{"version":"v2","runtime":"codex","root":{"templateName":"agent-template","model":{"provider":"OpenAI","name":"gpt-5"}` + suffix + `}}`
}

func environmentMap(t *testing.T, values []string) map[string]string {
	t.Helper()
	result := make(map[string]string, len(values))
	for _, entry := range values {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("invalid environment entry %q", entry)
		}
		if _, duplicate := result[name]; duplicate {
			t.Fatalf("duplicate environment entry %q", name)
		}
		result[name] = value
	}
	return result
}
