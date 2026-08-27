package managedruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

type fakeDocker struct {
	mu sync.Mutex

	imageDigests     []string
	imageVolumes     []string
	exists           bool
	id               string
	name             string
	image            string
	state            string
	labels           map[string]string
	environment      string
	envMode          os.FileMode
	createArgs       []string
	createError      error
	failBeforeCreate bool
	daemonEndpoint   string
}

func newFakeDocker(image string) *fakeDocker {
	return &fakeDocker{
		imageDigests: []string{image}, id: testDockerID, labels: map[string]string{},
		daemonEndpoint: "unix:///var/run/docker.sock",
	}
}

func (docker *fakeDocker) executor() *fakeExecutor {
	return &fakeExecutor{lookPath: "/usr/local/bin/docker", run: docker.run}
}

func (docker *fakeDocker) run(_ context.Context, command runner.Command) (runner.CommandResult, error) {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	arguments := command.Arguments
	if len(arguments) < 2 {
		return runner.CommandResult{}, fmt.Errorf("short Docker command")
	}
	switch arguments[0] + " " + arguments[1] {
	case "context inspect":
		raw, _ := json.Marshal(docker.daemonEndpoint)
		return runner.CommandResult{Stdout: string(raw)}, nil
	case "image inspect":
		if arguments[3] == "{{json .Config.Volumes}}" {
			volumes := map[string]struct{}{}
			for _, path := range docker.imageVolumes {
				volumes[path] = struct{}{}
			}
			raw, _ := json.Marshal(volumes)
			return runner.CommandResult{Stdout: string(raw)}, nil
		}
		raw, _ := json.Marshal(docker.imageDigests)
		return runner.CommandResult{Stdout: string(raw)}, nil
	case "container ls":
		if docker.exists {
			return runner.CommandResult{Stdout: docker.id + "\n"}, nil
		}
		return runner.CommandResult{}, nil
	case "container inspect":
		if !docker.exists {
			return runner.CommandResult{}, runner.ErrCommandFailed
		}
		format := arguments[3]
		switch format {
		case "{{json .Config.Labels}}":
			raw, _ := json.Marshal(docker.labels)
			return runner.CommandResult{Stdout: string(raw)}, nil
		case "{{.Config.Image}}":
			return runner.CommandResult{Stdout: docker.image + "\n"}, nil
		case "{{.State.Status}}":
			return runner.CommandResult{Stdout: docker.state + "\n"}, nil
		case "{{.Name}}":
			return runner.CommandResult{Stdout: "/" + docker.name + "\n"}, nil
		case readinessEnvFormat:
			for _, line := range strings.Split(docker.environment, "\n") {
				if strings.HasPrefix(line, readinessEnvName+"=") {
					return runner.CommandResult{Stdout: line + "\n"}, nil
				}
			}
			return runner.CommandResult{}, nil
		default:
			return runner.CommandResult{}, fmt.Errorf("unknown inspect format %q", format)
		}
	case "container create":
		if docker.exists {
			return runner.CommandResult{}, runner.ErrCommandFailed
		}
		docker.createArgs = slices.Clone(arguments)
		docker.labels = map[string]string{}
		for index := 2; index < len(arguments)-1; index++ {
			if arguments[index] == "--label" {
				key, value, _ := strings.Cut(arguments[index+1], "=")
				docker.labels[key] = value
				index++
			}
			if arguments[index] == "--env-file" {
				raw, err := os.ReadFile(arguments[index+1])
				if err != nil {
					return runner.CommandResult{}, err
				}
				info, err := os.Stat(arguments[index+1])
				if err != nil {
					return runner.CommandResult{}, err
				}
				docker.environment = string(raw)
				docker.envMode = info.Mode().Perm()
				index++
			}
		}
		if docker.createError != nil && docker.failBeforeCreate {
			return runner.CommandResult{}, docker.createError
		}
		docker.exists = true
		for index := 2; index+1 < len(arguments); index++ {
			if arguments[index] == "--name" {
				docker.name = arguments[index+1]
				break
			}
		}
		docker.image = arguments[len(arguments)-1]
		docker.state = "created"
		if docker.createError != nil {
			return runner.CommandResult{}, docker.createError
		}
		return runner.CommandResult{Stdout: docker.id + "\n"}, nil
	case "container start":
		docker.state = "running"
		return runner.CommandResult{Stdout: docker.id + "\n"}, nil
	case "container port":
		return runner.CommandResult{Stdout: "127.0.0.1:49153\n"}, nil
	case "container stop":
		docker.state = "exited"
		return runner.CommandResult{Stdout: docker.id + "\n"}, nil
	case "container rm":
		docker.exists = false
		docker.name = ""
		docker.state = ""
		return runner.CommandResult{Stdout: docker.id + "\n"}, nil
	default:
		return runner.CommandResult{}, fmt.Errorf("unexpected Docker command %q", strings.Join(arguments, " "))
	}
}

func (docker *fakeDocker) snapshot() (bool, string, os.FileMode, []string, map[string]string) {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	labels := make(map[string]string, len(docker.labels))
	for key, value := range docker.labels {
		labels[key] = value
	}
	return docker.exists, docker.environment, docker.envMode, slices.Clone(docker.createArgs), labels
}

func TestDockerControllerUsesPinnedImageExactResourcesAndPrivateEnvironment(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 1250, 1048576)
	docker := newFakeDocker(testImage)
	executor := docker.executor()
	probe := &fakeProbe{}
	controller, err := NewSlotController(config, executor, probe)
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.Start(context.Background(), activation); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := controller.Start(context.Background(), activation); err != nil {
		t.Fatalf("exact Start retry error = %v", err)
	}

	exists, environment, mode, arguments, labels := docker.snapshot()
	if !exists || mode != 0o600 {
		t.Fatalf("Docker exists/env mode = %t/%04o, want true/0600", exists, mode)
	}
	wantEnvironmentPrefix := "KAGENT_CONFIG_JSON=" + string(activation.ConfigJSON) + "\nKAGENT_AGENT_CARD_JSON=" + string(activation.AgentCardJSON) + "\n" + readinessEnvName + "="
	if !strings.HasPrefix(environment, wantEnvironmentPrefix) || !strings.HasSuffix(environment, "\n") {
		t.Fatalf("Docker environment file = %q, want exact declarative payload plus readiness nonce", environment)
	}
	readinessToken := strings.TrimSuffix(strings.TrimPrefix(environment, wantEnvironmentPrefix), "\n")
	if !readinessTokenPattern.MatchString(readinessToken) {
		t.Fatalf("Docker readiness nonce = %q", readinessToken)
	}
	for index, argument := range arguments {
		if argument == "--env-file" {
			if _, err := os.Stat(arguments[index+1]); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("temporary Docker environment file still exists: %v", err)
			}
		}
	}
	assertArgumentPair(t, arguments, "--name", "yourown-chat-codex-docker-0000-g11")
	assertArgumentPair(t, arguments, "--pull", "never")
	assertArgumentPair(t, arguments, "--log-driver", "none")
	assertArgumentPair(t, arguments, "--network", "bridge")
	assertArgumentPair(t, arguments, "--publish", "127.0.0.1::8081")
	assertArgumentPair(t, arguments, "--cpus", "1.25")
	assertArgumentPair(t, arguments, "--memory", "1048576")
	assertArgumentPair(t, arguments, "--memory-swap", "1048576")
	assertArgument(t, arguments, "--read-only")
	assertArgumentPair(t, arguments, "--user", "1000:1000")
	assertArgumentPair(t, arguments, "--cap-drop", "ALL")
	assertArgumentPair(t, arguments, "--security-opt", "no-new-privileges:true")
	assertArgumentPair(t, arguments, "--pids-limit", "1024")
	if arguments[len(arguments)-1] != testImage || slices.Contains(arguments, "--volume") || slices.Contains(arguments, "-v") || slices.Contains(arguments, "/bin/sh") {
		t.Fatalf("Docker create arguments violate exact spec: %#v", arguments)
	}
	if labels[slotLabel] != config.SlotID || labels[generationLabel] != "11" || labels[activationLabel] != activation.Digest() || labels[managedLabel] != "true" || labels[policyLabel] == "" || labels[readinessLabel] != readinessTokenDigest(readinessToken) {
		t.Fatalf("Docker labels = %#v", labels)
	}
	leaseInfo, err := os.Stat(dockerLeasePath(config, config.Generation))
	if err != nil || leaseInfo.Mode().Perm() != 0o600 {
		t.Fatalf("Docker lease mode = %v/%v, want owner-only regular file", leaseInfo, err)
	}
	for _, command := range executor.runCommands() {
		if strings.Contains(strings.Join(command.Arguments, "\x00"), string(activation.ConfigJSON)) || strings.Contains(strings.Join(command.Arguments, "\x00"), string(activation.AgentCardJSON)) {
			t.Fatal("declarative payload leaked into Docker argv")
		}
		for _, entry := range command.Environment {
			if strings.HasPrefix(entry, "KAGENT_") {
				t.Fatal("declarative payload leaked into Docker CLI environment")
			}
		}
	}
	if calls := probe.calls(); len(calls) != 2 || calls[0].Endpoint != "http://127.0.0.1:49153/readyz" || calls[0].Token != readinessToken || calls[1] != calls[0] {
		t.Fatalf("Docker readiness calls = %#v", calls)
	}

	if err := controller.Stop(context.Background(), activation); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := controller.Stop(context.Background(), activation); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
	if exists, _, _, _, _ := docker.snapshot(); exists {
		t.Fatal("Docker container still exists after Stop")
	}
}

func TestDockerExactRetryDoesNotReportAnExitedContainerAsRunning(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	controller, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := controller.Start(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
	docker.mu.Lock()
	docker.state = "exited"
	docker.mu.Unlock()
	if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "no longer running") {
		t.Fatalf("exited exact retry = %v", err)
	}
	if err := controller.Start(context.Background(), activation); err != nil {
		t.Fatalf("exited exact recovery = %v", err)
	}
	if err := controller.Stop(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
}

func TestDockerControllerNeverAdoptsAnUnleasedExistingContainer(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	firstExecutor := docker.executor()
	first, _ := NewSlotController(config, firstExecutor, &fakeProbe{})
	if err := first.Start(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dockerLeasePath(config, config.Generation)); err != nil {
		t.Fatal(err)
	}
	releaseControllerSlotLockForTest(t, first)

	secondExecutor := docker.executor()
	second, err := NewSlotController(config, secondExecutor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "no durable local launch lease") {
		t.Fatalf("unleased existing Start() error = %v", err)
	}
	for _, command := range secondExecutor.runCommands() {
		if len(command.Arguments) >= 2 && command.Arguments[0] == "container" && command.Arguments[1] == "create" {
			t.Fatal("unleased controller created a duplicate container")
		}
		if len(command.Arguments) >= 2 && command.Arguments[0] == "container" && command.Arguments[1] == "rm" {
			t.Fatal("unleased controller removed another controller's container")
		}
	}
	if exists, _, _, _, _ := docker.snapshot(); !exists {
		t.Fatal("unleased existing container was removed")
	}
	if err := second.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestDockerControllerRecoversAnExactDurableLocalLease(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	first, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := first.Start(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
	releaseControllerSlotLockForTest(t, first)
	secondExecutor := docker.executor()
	second, err := NewSlotController(config, secondExecutor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Start(context.Background(), activation); err != nil {
		t.Fatalf("durable recovery Start() = %v", err)
	}
	for _, command := range secondExecutor.runCommands() {
		if len(command.Arguments) >= 2 && command.Arguments[0] == "container" && command.Arguments[1] == "create" {
			t.Fatal("durable recovery created a duplicate container")
		}
	}
	if err := second.Stop(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
}

func TestDockerFreshTerminateRecoveryStopsExactDurableLease(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	termination := captureTerminationActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex))
	docker := newFakeDocker(testImage)
	first, err := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Start(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
	releaseControllerSlotLockForTest(t, first)
	second, err := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.RecoverStop(context.Background(), termination); err != nil {
		t.Fatalf("RecoverStop() = %v", err)
	}
	if exists, _, _, _, _ := docker.snapshot(); exists {
		t.Fatal("fresh Terminate recovery left the exact container running")
	}
	if _, err := os.Stat(dockerLeasePath(config, config.Generation)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh Terminate recovery left its lease: %v", err)
	}
	if err := second.RecoverStop(context.Background(), termination); err != nil {
		t.Fatalf("idempotent RecoverStop() = %v", err)
	}
	if err := second.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestDockerFreshTerminateRecoveryRejectsDifferentSpec(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	first, err := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Start(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
	releaseControllerSlotLockForTest(t, first)
	second, err := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	other := captureTerminationActivation(t, materialize.ProviderCodex, "33333333-3333-4333-8333-333333333333", testImage, validConfigJSON(materialize.ProviderCodex))
	if err := second.RecoverStop(context.Background(), other); err == nil || !strings.Contains(err.Error(), "exact termination identity") {
		t.Fatalf("RecoverStop() mismatched spec = %v", err)
	}
	if exists, _, _, _, _ := docker.snapshot(); !exists {
		t.Fatal("mismatched fresh Terminate removed the active container")
	}
	if err := second.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestDockerNewBrokerGenerationDrainsExactStaleGeneration(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	first, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := first.Start(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
	releaseControllerSlotLockForTest(t, first)

	config.Generation++
	secondExecutor := docker.executor()
	second, err := NewSlotController(config, secondExecutor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Start(context.Background(), activation); err != nil {
		t.Fatalf("new-generation Start() = %v", err)
	}
	_, _, _, arguments, labels := docker.snapshot()
	assertArgumentPair(t, arguments, "--name", "yourown-chat-codex-docker-0000-g12")
	if labels[generationLabel] != "12" {
		t.Fatalf("new-generation labels = %#v", labels)
	}
	removedStale := false
	for _, command := range secondExecutor.runCommands() {
		if len(command.Arguments) >= 2 && command.Arguments[0] == "container" && command.Arguments[1] == "rm" {
			removedStale = true
			break
		}
	}
	if !removedStale {
		t.Fatal("new Broker generation did not drain the stale container")
	}
	if err := second.Stop(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
}

func TestDockerNewGenerationCannotBypassStaleUncertainCreateLease(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	docker.createError = runner.ErrCommandFailed
	docker.failBeforeCreate = true
	first, err := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Start(context.Background(), activation); !errors.Is(err, ErrLifecycleUnknown) {
		t.Fatalf("first Start() = %v, want ErrLifecycleUnknown", err)
	}
	releaseControllerSlotLockForTest(t, first)

	docker.mu.Lock()
	docker.createError = nil
	docker.failBeforeCreate = false
	docker.mu.Unlock()
	config.Generation++
	secondExecutor := docker.executor()
	second, err := NewSlotController(config, secondExecutor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Start(context.Background(), activation); !errors.Is(err, ErrLifecycleUnknown) {
		t.Fatalf("new-generation Start() = %v, want stale ErrLifecycleUnknown", err)
	}
	for _, command := range secondExecutor.runCommands() {
		if len(command.Arguments) >= 2 && command.Arguments[0] == "container" && command.Arguments[1] == "create" {
			t.Fatal("new generation issued create while an older create remained uncertain")
		}
	}
	if err := second.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestDockerReadinessFailureRemovesOwnedContainer(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	controller, _ := NewSlotController(config, docker.executor(), &fakeProbe{err: errors.New("not ready")})
	if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "readiness failed") {
		t.Fatalf("Start() error = %v", err)
	}
	if exists, _, _, _, _ := docker.snapshot(); exists {
		t.Fatal("failed Docker activation was not cleaned up")
	}
}

func TestDockerRequiresImageUnderExactDigest(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	docker.imageDigests = []string{"registry.example/coding-agent@sha256:" + strings.Repeat("c", 64)}
	controller, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "required digest") {
		t.Fatalf("Start() error = %v", err)
	}
	if exists, _, _, arguments, _ := docker.snapshot(); exists || len(arguments) != 0 {
		t.Fatal("Docker create ran for an image without the exact RepoDigest")
	}
}

func TestDockerRejectsActivationOutsideOwnerImageMappingBeforeDaemonAccess(t *testing.T) {
	config := dockerConfigForTest(t)
	otherImage := "registry.example/other@sha256:" + strings.Repeat("c", 64)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, otherImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(otherImage)
	executor := docker.executor()
	controller, err := NewSlotController(config, executor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "no approved Docker mapping") {
		t.Fatalf("Start() owner image mapping error = %v", err)
	}
	if commands := executor.runCommands(); len(commands) != 0 {
		t.Fatalf("owner image rejection reached Docker daemon: %#v", commands)
	}
}

func TestDockerRejectsImageDeclaredWritableVolumes(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	docker.imageVolumes = []string{"/workspace"}
	controller, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "unsupported writable volumes") {
		t.Fatalf("Start() image volume error = %v", err)
	}
	if exists, _, _, arguments, _ := docker.snapshot(); exists || len(arguments) != 0 {
		t.Fatal("Docker create ran for an image-declared writable volume")
	}
}

func TestDockerCreateErrorReconcilesExactContainerWithoutDeletingIt(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	docker.createError = runner.ErrCommandFailed
	controller, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := controller.Start(context.Background(), activation); err != nil {
		t.Fatalf("reconciled Start() error = %v", err)
	}
	exists, _, _, arguments, _ := docker.snapshot()
	if !exists {
		t.Fatal("uncertain Docker create deleted a potentially concurrent container")
	}
	for index, argument := range arguments {
		if argument == "--env-file" {
			if _, err := os.Stat(arguments[index+1]); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("uncertain Docker create left its environment file: %v", err)
			}
		}
	}
	if err := controller.Stop(context.Background(), activation); err != nil {
		t.Fatalf("exact Stop() after uncertain create = %v", err)
	}
	if exists, _, _, _, _ := docker.snapshot(); exists {
		t.Fatal("exact termination did not remove the reconciled uncertain container")
	}
}

func TestDockerUncertainCreateNeverTreatsAbsenceAsDefinitiveCleanup(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	docker.createError = runner.ErrCommandFailed
	docker.failBeforeCreate = true
	controller, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := controller.Start(context.Background(), activation); !errors.Is(err, ErrLifecycleUnknown) {
		t.Fatalf("Start() error = %v, want ErrLifecycleUnknown", err)
	}
	if err := controller.Stop(context.Background(), activation); !errors.Is(err, ErrLifecycleUnknown) {
		t.Fatalf("Stop() absent uncertain create = %v, want ErrLifecycleUnknown", err)
	}
	docker.mu.Lock()
	docker.createError = nil
	docker.failBeforeCreate = false
	docker.mu.Unlock()
	if err := controller.Start(context.Background(), activation); !errors.Is(err, ErrLifecycleUnknown) {
		t.Fatalf("Start() after absent uncertain create = %v, want ErrLifecycleUnknown", err)
	}
}

func TestDockerRejectsRemoteDaemonBeforeLifecycleMutation(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	t.Setenv("DOCKER_HOST", "tcp://docker.example:2376")
	controller, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "local Unix-socket") {
		t.Fatalf("remote Docker error = %v", err)
	}
	if exists, _, _, arguments, _ := docker.snapshot(); exists || len(arguments) != 0 {
		t.Fatal("remote Docker policy reached container create")
	}
}

func TestDockerRejectsRemoteEffectiveContextBeforeLifecycleMutation(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	docker.daemonEndpoint = "ssh://builder.example"
	controller, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "local Unix-socket") {
		t.Fatalf("remote effective context error = %v", err)
	}
	if exists, _, _, arguments, _ := docker.snapshot(); exists || len(arguments) != 0 {
		t.Fatal("remote effective Docker context reached container create")
	}
}

func TestDockerUnleasedPausedContainerIsRejectedWithoutMutation(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	first, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := first.Start(context.Background(), activation); err != nil {
		t.Fatal(err)
	}
	docker.mu.Lock()
	docker.state = "paused"
	docker.mu.Unlock()
	if err := os.Remove(dockerLeasePath(config, config.Generation)); err != nil {
		t.Fatal(err)
	}
	releaseControllerSlotLockForTest(t, first)
	controller, err := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.Start(context.Background(), activation); err == nil || !strings.Contains(err.Error(), "no durable local launch lease") {
		t.Fatalf("paused Start() error = %v", err)
	}
	if err := controller.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists, _, _, _, _ := docker.snapshot(); !exists {
		t.Fatal("unleased paused container was mutated")
	}
}

func TestDockerPolicyRejectsUnsupportedNetworkAndWorkspace(t *testing.T) {
	base := dockerConfigForTest(t)
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "host network", mutate: func(config *Config) { config.Docker.Network = "host" }},
		{name: "named network", mutate: func(config *Config) { config.Docker.Network = "production" }},
		{name: "mutable owner image", mutate: func(config *Config) { config.Docker.Image = "registry.example/coding-agent:latest" }},
		{name: "unmounted workspace", mutate: func(config *Config) { config.Workspace = "/private/workspace" }},
		{name: "native policy", mutate: func(config *Config) { config.Native.Image = testImage }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := base
			test.mutate(&config)
			if _, err := NewSlotController(config, newFakeDocker(testImage).executor(), &fakeProbe{}); err == nil {
				t.Fatal("NewSlotController() unexpectedly accepted unsupported Docker policy")
			}
		})
	}
}

func assertArgumentPair(t *testing.T, arguments []string, name, value string) {
	t.Helper()
	for index := 0; index+1 < len(arguments); index++ {
		if arguments[index] == name && arguments[index+1] == value {
			return
		}
	}
	t.Fatalf("arguments %#v do not contain %q %q", arguments, name, value)
}

func assertArgument(t *testing.T, arguments []string, value string) {
	t.Helper()
	if !slices.Contains(arguments, value) {
		t.Fatalf("arguments %#v do not contain %q", arguments, value)
	}
}
