package managedruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimeinput"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

type fakeDocker struct {
	mu sync.Mutex

	imageDigests     []string
	imageVolumes     []string
	imageEnvironment []string
	imageLabels      map[string]string
	exists           bool
	id               string
	name             string
	image            string
	state            string
	labels           map[string]string
	environment      []string
	envMode          os.FileMode
	mounts           []containerMount
	tmpfs            map[string]string
	entrypoint       []string
	command          []string
	createArgs       []string
	createError      error
	failBeforeCreate bool
	daemonEndpoint   string
	consumeToken     bool
	startedTokens    []string
}

func newFakeDocker(image string) *fakeDocker {
	return &fakeDocker{
		imageDigests: []string{image}, id: testDockerID, labels: map[string]string{},
		imageLabels:    map[string]string{dockerImageContractLabel: dockerImageContractVersion},
		daemonEndpoint: "unix:///var/run/docker.sock", consumeToken: true,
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
		if arguments[3] == "{{json .Config.Env}}" {
			raw, _ := json.Marshal(docker.imageEnvironment)
			return runner.CommandResult{Stdout: string(raw)}, nil
		}
		if arguments[3] == "{{json .Config.Labels}}" {
			raw, _ := json.Marshal(docker.imageLabels)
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
		case "{{json .Config.Env}}":
			raw, _ := json.Marshal(docker.environment)
			return runner.CommandResult{Stdout: string(raw)}, nil
		case "{{json .Mounts}}":
			raw, _ := json.Marshal(docker.mounts)
			return runner.CommandResult{Stdout: string(raw)}, nil
		case "{{json .HostConfig.Tmpfs}}":
			raw, _ := json.Marshal(docker.tmpfs)
			return runner.CommandResult{Stdout: string(raw)}, nil
		case "{{json .Config.Entrypoint}}":
			raw, _ := json.Marshal(docker.entrypoint)
			return runner.CommandResult{Stdout: string(raw)}, nil
		case "{{json .Config.Cmd}}":
			raw, _ := json.Marshal(docker.command)
			return runner.CommandResult{Stdout: string(raw)}, nil
		default:
			return runner.CommandResult{}, fmt.Errorf("unknown inspect format %q", format)
		}
	case "container create":
		if docker.exists {
			return runner.CommandResult{}, runner.ErrCommandFailed
		}
		docker.createArgs = slices.Clone(arguments)
		docker.labels = map[string]string{}
		docker.environment = nil
		docker.mounts = nil
		docker.tmpfs = map[string]string{}
		docker.entrypoint = nil
		docker.command = nil
		imageIndex := -1
		for index, argument := range arguments {
			if pinnedImagePattern.MatchString(argument) {
				if imageIndex != -1 {
					return runner.CommandResult{}, fmt.Errorf("multiple fake Docker images")
				}
				imageIndex = index
			}
		}
		if imageIndex < 2 {
			return runner.CommandResult{}, fmt.Errorf("missing fake Docker image")
		}
		for index := 2; index < imageIndex; index++ {
			switch arguments[index] {
			case "--label":
				key, value, _ := strings.Cut(arguments[index+1], "=")
				docker.labels[key] = value
				index++
			case "--env-file":
				raw, err := os.ReadFile(arguments[index+1])
				if err != nil {
					return runner.CommandResult{}, err
				}
				info, err := os.Stat(arguments[index+1])
				if err != nil {
					return runner.CommandResult{}, err
				}
				docker.environment = append(docker.environment, strings.Fields(string(raw))...)
				docker.envMode = info.Mode().Perm()
				index++
			case "--env":
				docker.environment = append(docker.environment, arguments[index+1])
				index++
			case "--mount":
				mount, err := parseFakeDockerMount(arguments[index+1])
				if err != nil {
					return runner.CommandResult{}, err
				}
				docker.mounts = append(docker.mounts, mount)
				index++
			case "--tmpfs":
				destination, options, ok := strings.Cut(arguments[index+1], ":")
				if !ok {
					return runner.CommandResult{}, fmt.Errorf("invalid fake tmpfs")
				}
				docker.tmpfs[destination] = options
				index++
			case "--entrypoint":
				docker.entrypoint = []string{arguments[index+1]}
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
		docker.image = arguments[imageIndex]
		docker.command = slices.Clone(arguments[imageIndex+1:])
		docker.state = "created"
		if docker.createError != nil {
			return runner.CommandResult{}, docker.createError
		}
		return runner.CommandResult{Stdout: docker.id + "\n"}, nil
	case "container start":
		if docker.consumeToken {
			for _, mount := range docker.mounts {
				if mount.Destination == "/run/yourown-chat-secret" {
					tokenPath := filepath.Join(mount.Source, "transport-token")
					raw, err := os.ReadFile(tokenPath)
					if err != nil {
						return runner.CommandResult{}, err
					}
					docker.startedTokens = append(docker.startedTokens, string(raw))
					if err := os.Remove(tokenPath); err != nil {
						return runner.CommandResult{}, err
					}
				}
			}
		}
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
	return docker.exists, strings.Join(docker.environment, "\n"), docker.envMode, slices.Clone(docker.createArgs), labels
}

func (docker *fakeDocker) tokenStarts() []string {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	return slices.Clone(docker.startedTokens)
}

func parseFakeDockerMount(raw string) (containerMount, error) {
	result := containerMount{Type: "bind", RW: true}
	for _, field := range strings.Split(raw, ",") {
		name, value, hasValue := strings.Cut(field, "=")
		switch {
		case name == "type" && hasValue:
			result.Type = value
		case (name == "source" || name == "src") && hasValue:
			result.Source = value
		case (name == "destination" || name == "dst") && hasValue:
			result.Destination = value
		case name == "readonly" && !hasValue:
			result.RW = false
		default:
			return containerMount{}, fmt.Errorf("invalid fake mount field %q", field)
		}
	}
	if result.Source == "" || result.Destination == "" {
		return containerMount{}, fmt.Errorf("incomplete fake mount")
	}
	return result, nil
}

func TestDockerControllerUsesPinnedImageExactResourcesAndMountedInput(t *testing.T) {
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
	if !exists || environment != "" || mode != 0 {
		t.Fatalf("Docker exists/environment = %t/%q/%04o, want true/empty", exists, environment, mode)
	}
	lease, err := (&dockerLauncher{config: config}).loadDockerLease(activation)
	if err != nil || lease == nil {
		t.Fatalf("load Docker lease failed: present=%t, err=%v", lease != nil, err)
	}
	readinessToken := lease.ReadinessToken
	if !readinessTokenPattern.MatchString(readinessToken) {
		t.Fatalf("Docker readiness nonce validity = false (length %d)", len(readinessToken))
	}
	paths := inputPaths(config, config.Generation)
	for path, content := range map[string][]byte{
		filepath.Join(paths.public, managedruntimeinput.ConfigFileName):     activation.ConfigJSON,
		filepath.Join(paths.public, managedruntimeinput.AgentCardFileName):  activation.AgentCardJSON,
		filepath.Join(paths.public, managedruntimeinput.ActivationFileName): []byte(activation.Digest()),
	} {
		raw, readErr := os.ReadFile(path)
		info, statErr := os.Lstat(path)
		if readErr != nil || statErr != nil || !slices.Equal(raw, content) || info.Mode().Perm() != 0o600 {
			t.Fatalf("mounted public input %q = %q/%v/%v", path, raw, readErr, statErr)
		}
	}
	if _, err := os.Lstat(filepath.Join(paths.secret, managedruntimeinput.TransportFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("one-shot Docker token was not consumed: %v", err)
	}
	for _, argument := range arguments {
		if argument == "--env-file" || argument == "--env" {
			t.Fatalf("Docker create persisted managed environment: %#v", arguments)
		}
	}
	assertArgumentPair(t, arguments, "--name", "yourown-chat-codex-docker-0000-g11")
	assertArgumentPair(t, arguments, "--pull", "never")
	assertArgumentPair(t, arguments, "--log-driver", "none")
	assertArgumentPair(t, arguments, "--entrypoint", dockerRuntimeEntrypoint)
	assertArgumentPair(t, arguments, "--network", "bridge")
	assertArgumentPair(t, arguments, "--publish", "127.0.0.1::8081")
	assertArgumentPair(t, arguments, "--cpus", "1.25")
	assertArgumentPair(t, arguments, "--memory", "1048576")
	assertArgumentPair(t, arguments, "--memory-swap", "1048576")
	assertArgument(t, arguments, "--read-only")
	uid, gid, err := currentUserDockerIdentity()
	if err != nil {
		t.Fatal(err)
	}
	assertArgumentPair(t, arguments, "--user", uid+":"+gid)
	assertArgumentPair(t, arguments, "--cap-drop", "ALL")
	assertArgumentPair(t, arguments, "--security-opt", "no-new-privileges:true")
	assertArgumentPair(t, arguments, "--pids-limit", "1024")
	assertArgumentPair(t, arguments, "--mount", "type=bind,source="+paths.public+",destination="+managedruntimeinput.ContainerDirectory+",readonly")
	assertArgumentPair(t, arguments, "--mount", "type=bind,source="+paths.secret+",destination="+managedruntimeinput.ContainerSecretDirectory)
	wantRuntimeTail := append([]string{testImage}, dockerRuntimeCommand()...)
	if len(arguments) < len(wantRuntimeTail) || !slices.Equal(arguments[len(arguments)-len(wantRuntimeTail):], wantRuntimeTail) || slices.Contains(arguments, "--volume") || slices.Contains(arguments, "-v") || slices.Contains(arguments, "/bin/sh") {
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
	if calls := probe.calls(); len(calls) != 2 || calls[0].Endpoint != "http://127.0.0.1:49153/readyz" || calls[0].ReadinessToken != readinessToken || calls[0].TransportToken != readinessToken || calls[1] != calls[0] {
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
	for _, directory := range []string{paths.public, paths.secret} {
		if _, err := os.Lstat(directory); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Docker input directory remains after definitive Stop: %v", err)
		}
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

func TestDockerExitedRecoveryRecreatesTheSameOneShotLeaseToken(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	first, err := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Start(t.Context(), activation); err != nil {
		t.Fatal(err)
	}
	starts := docker.tokenStarts()
	if len(starts) != 1 || !readinessTokenPattern.MatchString(starts[0]) {
		t.Fatalf("initial one-shot token consumption count = %d", len(starts))
	}
	docker.mu.Lock()
	docker.state = "exited"
	docker.mu.Unlock()
	releaseControllerSlotLockForTest(t, first)

	second, err := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Start(t.Context(), activation); err != nil {
		t.Fatalf("exited recovery Start() = %v", err)
	}
	starts = docker.tokenStarts()
	if len(starts) != 2 || starts[1] != starts[0] {
		t.Fatalf("recovered one-shot token identities = %d/equal=%t", len(starts), len(starts) == 2 && starts[1] == starts[0])
	}
	tokenPath := filepath.Join(inputPaths(config, config.Generation).secret, managedruntimeinput.TransportFileName)
	if _, err := os.Lstat(tokenPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered runtime did not consume transient token: %v", err)
	}
	if err := second.Stop(t.Context(), activation); err != nil {
		t.Fatal(err)
	}
}

func TestDockerRunningRecoveryNeverRecreatesOneShotToken(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	first, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := first.Start(t.Context(), activation); err != nil {
		t.Fatal(err)
	}
	releaseControllerSlotLockForTest(t, first)
	second, err := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Start(t.Context(), activation); err != nil {
		t.Fatalf("running recovery Start() = %v", err)
	}
	if starts := docker.tokenStarts(); len(starts) != 1 {
		t.Fatalf("running recovery container starts = %d, want 1", len(starts))
	}
	tokenPath := filepath.Join(inputPaths(config, config.Generation).secret, managedruntimeinput.TransportFileName)
	if _, err := os.Lstat(tokenPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("running recovery recreated one-shot token: %v", err)
	}
	if err := second.Stop(t.Context(), activation); err != nil {
		t.Fatal(err)
	}
}

func TestDockerRecoveryRejectsUnsafeTransientInputAndCleansAfterRemoval(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, Config, *fakeDocker) string
	}{
		{name: "symlink token", mutate: func(t *testing.T, config Config, docker *fakeDocker) string {
			docker.mu.Lock()
			docker.state = "exited"
			docker.mu.Unlock()
			target := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(target, []byte("sentinel"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(inputPaths(config, config.Generation).secret, managedruntimeinput.TransportFileName)); err != nil {
				t.Fatal(err)
			}
			return target
		}},
		{name: "permissive secret directory", mutate: func(t *testing.T, config Config, _ *fakeDocker) string {
			if err := os.Chmod(inputPaths(config, config.Generation).secret, 0o755); err != nil {
				t.Fatal(err)
			}
			return ""
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := dockerConfigForTest(t)
			activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
			docker := newFakeDocker(testImage)
			first, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
			if err := first.Start(t.Context(), activation); err != nil {
				t.Fatal(err)
			}
			sentinel := test.mutate(t, config, docker)
			releaseControllerSlotLockForTest(t, first)
			second, err := NewSlotController(config, docker.executor(), &fakeProbe{})
			if err != nil {
				t.Fatal(err)
			}
			if err := second.Start(t.Context(), activation); err == nil {
				t.Fatal("unsafe transient input was accepted")
			}
			if starts := docker.tokenStarts(); len(starts) != 1 {
				t.Fatalf("unsafe input caused %d container starts, want 1", len(starts))
			}
			if err := second.Drain(t.Context()); err != nil {
				t.Fatalf("Drain() after definitive container removal = %v", err)
			}
			if exists, _, _, _, _ := docker.snapshot(); exists {
				t.Fatal("unsafe transient input prevented exact container removal")
			}
			paths := inputPaths(config, config.Generation)
			for _, path := range []string{paths.public, paths.secret, dockerLeasePath(config, config.Generation)} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("post-removal cleanup left %q: %v", path, err)
				}
			}
			if sentinel != "" {
				raw, err := os.ReadFile(sentinel)
				if err != nil || string(raw) != "sentinel" {
					t.Fatalf("cleanup followed the untrusted symlink: %q, %v", raw, err)
				}
			}
		})
	}
}

func TestDockerStopQuarantinesUntrustedSecretContentsWithoutFollowingSymlinks(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, string) string
	}{
		{name: "unexpected symlink", mutate: func(t *testing.T, directory string) string {
			sentinel := filepath.Join(t.TempDir(), "sentinel")
			if err := os.WriteFile(sentinel, []byte("outside"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(sentinel, filepath.Join(directory, "unexpected")); err != nil {
				t.Fatal(err)
			}
			return sentinel
		}},
		{name: "mode zero with nested data", mutate: func(t *testing.T, directory string) string {
			nested := filepath.Join(directory, "nested")
			if err := os.Mkdir(nested, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(nested, "data"), []byte("untrusted"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(nested, 0); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(directory, 0); err != nil {
				t.Fatal(err)
			}
			return ""
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := dockerConfigForTest(t)
			activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
			docker := newFakeDocker(testImage)
			controller, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
			if err := controller.Start(t.Context(), activation); err != nil {
				t.Fatal(err)
			}
			paths := inputPaths(config, config.Generation)
			sentinel := test.mutate(t, paths.secret)
			t.Cleanup(func() { _ = os.Chmod(paths.secret, 0o700) })
			if err := controller.Stop(t.Context(), activation); err != nil {
				t.Fatalf("Stop() with untrusted secret contents = %v", err)
			}
			if exists, _, _, _, _ := docker.snapshot(); exists {
				t.Fatal("container remains after exact Stop")
			}
			for _, path := range []string{paths.public, paths.secret, paths.public + ".cleanup", paths.secret + ".cleanup", dockerLeasePath(config, config.Generation)} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("post-removal quarantine left %q: %v", path, err)
				}
			}
			if sentinel != "" {
				raw, err := os.ReadFile(sentinel)
				if err != nil || string(raw) != "outside" {
					t.Fatalf("quarantine cleanup followed symlink: %q, %v", raw, err)
				}
			}
		})
	}
}

func TestDockerRecoveryRejectsLegacyEnvironmentAndMountDrift(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*fakeDocker)
	}{
		{name: "legacy Config.Env", mutate: func(docker *fakeDocker) {
			docker.environment = []string{readinessEnvName + "=" + strings.Repeat("a", 64)}
		}},
		{name: "public writable", mutate: func(docker *fakeDocker) { docker.mounts[0].RW = true }},
		{name: "swapped source", mutate: func(docker *fakeDocker) { docker.mounts[0].Source = docker.mounts[1].Source }},
		{name: "extra volume", mutate: func(docker *fakeDocker) {
			docker.mounts = append(docker.mounts, containerMount{Type: "volume", Source: "other", Destination: "/other", RW: true})
		}},
		{name: "wrong tmpfs", mutate: func(docker *fakeDocker) { docker.tmpfs["/tmp"] = "rw,size=1" }},
		{name: "wrong entrypoint", mutate: func(docker *fakeDocker) { docker.entrypoint = []string{"/bin/false"} }},
		{name: "wrong command", mutate: func(docker *fakeDocker) { docker.command = []string{"other"} }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := dockerConfigForTest(t)
			activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
			docker := newFakeDocker(testImage)
			first, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
			if err := first.Start(t.Context(), activation); err != nil {
				t.Fatal(err)
			}
			releaseControllerSlotLockForTest(t, first)
			docker.mu.Lock()
			test.mutate(docker)
			docker.mu.Unlock()
			second, err := NewSlotController(config, docker.executor(), &fakeProbe{})
			if err != nil {
				t.Fatal(err)
			}
			if err := second.Start(t.Context(), activation); err == nil {
				t.Fatal("drifted Docker container was adopted")
			}
			if exists, _, _, _, _ := docker.snapshot(); !exists {
				t.Fatal("drifted Docker container was mutated")
			}
			if starts := docker.tokenStarts(); len(starts) != 1 {
				t.Fatalf("drifted Docker container start count = %d, want 1", len(starts))
			}
			if err := second.Drain(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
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
	paths := inputPaths(config, config.Generation)
	for _, directory := range []string{paths.public, paths.secret} {
		if _, err := os.Lstat(directory); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("readiness-failed input directory remains: %v", err)
		}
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

func TestDockerRejectsImageManagedEnvironmentBeforeCreate(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	docker.imageEnvironment = []string{"PATH=/usr/bin", "KAGENT_CONFIG_JSON=legacy"}
	controller, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := controller.Start(t.Context(), activation); err == nil || !strings.Contains(err.Error(), "image environment") {
		t.Fatalf("managed image environment Start() = %v", err)
	}
	if exists, _, _, arguments, _ := docker.snapshot(); exists || len(arguments) != 0 {
		t.Fatal("incompatible image environment reached container create")
	}
}

func TestDockerRejectsImageActivationPayloadUnderAlternateEnvironmentNameBeforeCreate(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	docker.imageEnvironment = []string{"PATH=/usr/bin", "OTHER=" + string(activation.ConfigJSON)}
	controller, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
	if err := controller.Start(t.Context(), activation); err == nil || !strings.Contains(err.Error(), "exact activation") {
		t.Fatalf("managed image activation payload Start() = %v", err)
	}
	if exists, _, _, arguments, _ := docker.snapshot(); exists || len(arguments) != 0 {
		t.Fatal("image-embedded activation payload reached container create")
	}
	paths := inputPaths(config, config.Generation)
	for _, path := range []string{paths.public, paths.secret, dockerLeasePath(config, config.Generation)} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("image preflight failure left managed state at %q: %v", path, err)
		}
	}
}

func TestDockerRequiresExactManagedRuntimeImageContractBeforeCreate(t *testing.T) {
	for _, test := range []struct {
		name   string
		labels map[string]string
	}{
		{name: "missing", labels: map[string]string{}},
		{name: "wrong version", labels: map[string]string{dockerImageContractLabel: "v0"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := dockerConfigForTest(t)
			activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
			docker := newFakeDocker(testImage)
			docker.imageLabels = test.labels
			controller, _ := NewSlotController(config, docker.executor(), &fakeProbe{})
			if err := controller.Start(t.Context(), activation); err == nil || !strings.Contains(err.Error(), "runtime contract") {
				t.Fatalf("managed image contract Start() = %v", err)
			}
			if exists, _, _, arguments, _ := docker.snapshot(); exists || len(arguments) != 0 {
				t.Fatal("incompatible managed image reached container create")
			}
			paths := inputPaths(config, config.Generation)
			for _, path := range []string{paths.public, paths.secret, dockerLeasePath(config, config.Generation)} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("image contract rejection left managed state at %q: %v", path, err)
				}
			}
		})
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
	for _, argument := range arguments {
		if argument == "--env-file" || argument == "--env" {
			t.Fatalf("reconciled Docker create persisted managed environment: %#v", arguments)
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
	paths := inputPaths(config, config.Generation)
	for _, directory := range []string{paths.public, paths.secret} {
		if info, err := os.Lstat(directory); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("uncertain create did not retain private input directory: %v, %v", info, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(paths.secret, managedruntimeinput.TransportFileName)); err != nil {
		t.Fatalf("uncertain create did not retain one-shot token: %v", err)
	}
	if _, err := os.Lstat(dockerLeasePath(config, config.Generation)); err != nil {
		t.Fatalf("uncertain create did not retain durable lease: %v", err)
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

func TestDockerPolicyRejectsRootIdentityAndCommaMountPath(t *testing.T) {
	if _, _, err := dockerIdentity(0, 0); err == nil {
		t.Fatal("Docker root identity was accepted")
	}
	config := dockerConfigForTest(t)
	parent := filepath.Join(t.TempDir(), "comma,parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	slot := filepath.Join(parent, config.SlotID)
	if err := os.Mkdir(slot, 0o700); err != nil {
		t.Fatal(err)
	}
	config.SlotDirectory = slot
	if _, err := NewSlotController(config, newFakeDocker(testImage).executor(), &fakeProbe{}); err == nil || !strings.Contains(err.Error(), "mount contract") {
		t.Fatalf("comma mount path NewSlotController() = %v", err)
	}
}

func TestDockerRootIdentityFailsBeforeDaemonOrLifecycleMutation(t *testing.T) {
	config := dockerConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	docker := newFakeDocker(testImage)
	executor := docker.executor()
	controller, err := NewSlotController(config, executor, &fakeProbe{})
	if err != nil {
		t.Fatal(err)
	}
	controller.launcher.(*dockerLauncher).identity = func() (string, string, error) {
		return dockerIdentity(0, 0)
	}
	if err := controller.Start(t.Context(), activation); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("root identity Start() = %v", err)
	}
	if commands := executor.runCommands(); len(commands) != 0 {
		t.Fatalf("root identity reached Docker daemon: %#v", commands)
	}
	paths := inputPaths(config, config.Generation)
	for _, path := range []string{paths.public, paths.secret, dockerLeasePath(config, config.Generation)} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("root identity rejection left managed state at %q: %v", path, err)
		}
	}
	if err := controller.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestDockerMountVerificationAcceptsDockerTmpfsInspectEntries(t *testing.T) {
	config := dockerConfigForTest(t)
	paths := inputPaths(config, config.Generation)
	tmpfs, err := dockerTmpfsPolicy()
	if err != nil {
		t.Fatal(err)
	}
	container := containerInfo{
		mounts: []containerMount{
			{Type: "bind", Source: paths.public, Destination: managedruntimeinput.ContainerDirectory, RW: false},
			{Type: "bind", Source: paths.secret, Destination: managedruntimeinput.ContainerSecretDirectory, RW: true},
			{Type: "tmpfs", Destination: "/tmp", RW: true},
			{Type: "tmpfs", Destination: "/home/agent/.cache", RW: true},
		},
		tmpfs: tmpfs,
	}
	if err := (&dockerLauncher{config: config}).verifyContainerMounts(container, config.Generation); err != nil {
		t.Fatalf("real-format tmpfs Mounts fixture rejected: %v", err)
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
