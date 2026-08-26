package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	_ Runner   = (*NativeRunner)(nil)
	_ Runner   = (*DockerRunner)(nil)
	_ Executor = (*OSExecutor)(nil)
)

func TestNativeRunnerValidate(t *testing.T) {
	workspace := t.TempDir()
	slotDirectory := createNativeSlotDirectory(t, "agent-01")
	base := NativeConfig{
		Config:        LogicalConfig{Mode: ModeNative, InstanceID: "agent-01", Workspace: workspace},
		Executable:    "local-agent-host",
		Environment:   []string{"PATH=/usr/bin", "HOME=/tmp/agent"},
		SlotDirectory: slotDirectory,
	}

	tests := []struct {
		name        string
		mutate      func(*NativeConfig)
		lookPathErr error
		wantError   string
	}{
		{name: "valid"},
		{
			name: "wrong mode",
			mutate: func(config *NativeConfig) {
				config.Config.Mode = ModeDocker
			},
			wantError: "runner mode",
		},
		{
			name: "invalid instance ID",
			mutate: func(config *NativeConfig) {
				config.Config.InstanceID = "bad id"
			},
			wantError: "instance ID",
		},
		{
			name: "transport-incompatible instance ID",
			mutate: func(config *NativeConfig) {
				config.Config.InstanceID = "Agent_01"
			},
			wantError: "lowercase DNS label",
		},
		{
			name: "relative workspace",
			mutate: func(config *NativeConfig) {
				config.Config.Workspace = "relative"
			},
			wantError: "absolute path",
		},
		{
			name: "missing executable",
			mutate: func(config *NativeConfig) {
				config.Executable = ""
			},
			wantError: "executable is required",
		},
		{
			name:        "unresolved executable",
			lookPathErr: errors.New("not found"),
			wantError:   "not found",
		},
		{
			name: "raw host credential",
			mutate: func(config *NativeConfig) {
				config.Environment = append(config.Environment, "AGENT_HOST_BEARER_TOKEN=secret")
			},
			wantError: "use AGENT_HOST_BEARER_TOKEN_FILE",
		},
		{
			name: "case-insensitive raw host credential",
			mutate: func(config *NativeConfig) {
				config.Environment = append(config.Environment, "agent_host_bearer_token=secret")
			},
			wantError: "use AGENT_HOST_BEARER_TOKEN_FILE",
		},
		{
			name: "raw connector credential",
			mutate: func(config *NativeConfig) {
				config.Environment = append(config.Environment, "AGENT_HOST_CONNECTOR_TOKEN=secret")
			},
			wantError: "use AGENT_HOST_CONNECTOR_TOKEN_FILE",
		},
		{
			name: "provider credential",
			mutate: func(config *NativeConfig) {
				config.Environment = append(config.Environment, "OPENAI_API_KEY=secret")
			},
			wantError: "installed Codex client",
		},
		{
			name: "reserved identity",
			mutate: func(config *NativeConfig) {
				config.Environment = append(config.Environment, "AGENT_HOST_INSTANCE_ID=override")
			},
			wantError: "managed by the runner",
		},
		{
			name: "case-insensitive reserved state",
			mutate: func(config *NativeConfig) {
				config.Environment = append(config.Environment, "agent_host_state_file=/tmp/shared")
			},
			wantError: "managed by the runner",
		},
		{
			name: "duplicate environment",
			mutate: func(config *NativeConfig) {
				config.Environment = append(config.Environment, "PATH=/other")
			},
			wantError: "duplicated",
		},
		{
			name: "malformed environment",
			mutate: func(config *NativeConfig) {
				config.Environment = append(config.Environment, "MALFORMED")
			},
			wantError: "NAME=VALUE",
		},
		{
			name: "slot basename mismatch",
			mutate: func(config *NativeConfig) {
				config.SlotDirectory = createNativeSlotDirectory(t, "different-slot")
			},
			wantError: "basename must match",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := base
			config.Environment = cloneStrings(base.Environment)
			if test.mutate != nil {
				test.mutate(&config)
			}
			executor := &fakeExecutor{lookPath: "/resolved/local-agent-host", lookPathErr: test.lookPathErr}
			err := NewNativeRunner(config, executor).Validate(context.Background())
			assertErrorContains(t, err, test.wantError)
		})
	}
}

func TestNativeRunnerLifecycle(t *testing.T) {
	workspace := t.TempDir()
	slotDirectory := createNativeSlotDirectory(t, "agent-01")
	process := newFakeProcess(true)
	executor := &fakeExecutor{lookPath: "/resolved/local-agent-host", startProcess: process}
	arguments := []string{"--example"}
	environment := []string{"PATH=/usr/bin", "HOME=/tmp/agent"}
	config := NativeConfig{
		Config:        LogicalConfig{Mode: ModeNative, InstanceID: "agent-01", Workspace: workspace},
		Executable:    "local-agent-host",
		Arguments:     arguments,
		Environment:   environment,
		SlotDirectory: slotDirectory,
	}
	runner := NewNativeRunner(config, executor)

	arguments[0] = "--mutated"
	environment[0] = "PATH=/mutated"

	if err := runner.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := runner.Start(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second Start() error = %v, want ErrAlreadyRunning", err)
	}
	status, err := runner.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.State != StateRunning {
		t.Fatalf("Status().State = %q, want %q", status.State, StateRunning)
	}
	wantLogical := config.Config
	wantLogical.Workspace = mustEvalSymlinks(t, workspace)
	if got := runner.LogicalConfig(); got != wantLogical {
		t.Fatalf("LogicalConfig() = %#v, want %#v", got, wantLogical)
	}

	commands := executor.startCommands()
	if len(commands) != 1 {
		t.Fatalf("Start commands = %d, want 1", len(commands))
	}
	wantCommand := Command{
		Path:      "/resolved/local-agent-host",
		Arguments: []string{"--example"},
		Directory: mustEvalSymlinks(t, workspace),
		Environment: []string{
			"PATH=/usr/bin",
			"HOME=/tmp/agent",
			"AGENT_HOST_INSTANCE_ID=agent-01",
			"AGENT_HOST_WORKSPACE=" + mustEvalSymlinks(t, workspace),
			"AGENT_HOST_STATE_FILE=" + filepath.Join(mustEvalSymlinks(t, slotDirectory), "sessions.json"),
			"CODEX_HOME=" + filepath.Join(mustEvalSymlinks(t, slotDirectory), "codex"),
			"CLAUDE_CONFIG_DIR=" + filepath.Join(mustEvalSymlinks(t, slotDirectory), "claude"),
		},
	}
	if !reflect.DeepEqual(commands[0], wantCommand) {
		t.Fatalf("Start command = %#v, want %#v", commands[0], wantCommand)
	}

	if err := runner.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	status, err = runner.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() after stop error = %v", err)
	}
	if status.State != StateStopped {
		t.Fatalf("Status().State after stop = %q, want %q", status.State, StateStopped)
	}
	if got := process.terminateCalls(); got != 1 {
		t.Fatalf("Terminate calls = %d, want 1", got)
	}
	if err := runner.Stop(context.Background()); err != nil {
		t.Fatalf("idempotent Stop() error = %v", err)
	}
}

func TestNativeRunnerKeepsCanonicalWorkspace(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "workspace-link")
	if err := os.Symlink(workspace, alias); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	runner := NewNativeRunner(NativeConfig{
		Config:        LogicalConfig{Mode: ModeNative, InstanceID: "agent-01", Workspace: alias},
		Executable:    "local-agent-host",
		SlotDirectory: createNativeSlotDirectory(t, "agent-01"),
	}, &fakeExecutor{lookPath: "/resolved/local-agent-host"})

	if err := runner.Validate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := runner.LogicalConfig().Workspace, mustEvalSymlinks(t, workspace); got != want {
		t.Fatalf("canonical workspace = %q, want %q", got, want)
	}
}

func TestNativeRunnerRejectsNonPrivateSlotState(t *testing.T) {
	workspace := t.TempDir()
	slotDirectory := createNativeSlotDirectory(t, "agent-01")
	if err := os.Chmod(filepath.Join(slotDirectory, "codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := NewNativeRunner(NativeConfig{
		Config:        LogicalConfig{Mode: ModeNative, InstanceID: "agent-01", Workspace: workspace},
		Executable:    "local-agent-host",
		SlotDirectory: slotDirectory,
	}, &fakeExecutor{lookPath: "/resolved/local-agent-host"})

	err := runner.Validate(context.Background())
	assertErrorContains(t, err, "Codex home must not be accessible")
}

func TestNativeRunnerRejectsExposedStateFile(t *testing.T) {
	workspace := t.TempDir()
	slotDirectory := createNativeSlotDirectory(t, "agent-01")
	writeTestFile(t, slotDirectory, "sessions.json", 0o644)
	runner := NewNativeRunner(NativeConfig{
		Config:        LogicalConfig{Mode: ModeNative, InstanceID: "agent-01", Workspace: workspace},
		Executable:    "local-agent-host",
		SlotDirectory: slotDirectory,
	}, &fakeExecutor{lookPath: "/resolved/local-agent-host"})

	err := runner.Validate(context.Background())
	assertErrorContains(t, err, "state file must not be accessible")
}

func TestNativeRunnerExitAndStopTimeout(t *testing.T) {
	tests := []struct {
		name      string
		process   *fakeProcess
		action    func(*NativeRunner, *fakeProcess) error
		wantState State
		wantError error
		wantKills int
	}{
		{
			name:    "unexpected failure",
			process: newFakeProcess(false),
			action: func(_ *NativeRunner, process *fakeProcess) error {
				process.finish(errors.New("failed"))
				return nil
			},
			wantState: StateFailed,
		},
		{
			name:    "stop timeout kills process group",
			process: newFakeProcess(false),
			action: func(runner *NativeRunner, _ *fakeProcess) error {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return runner.Stop(ctx)
			},
			wantState: StateStopping,
			wantError: context.Canceled,
			wantKills: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			workspace := t.TempDir()
			executor := &fakeExecutor{lookPath: "/resolved/local-agent-host", startProcess: test.process}
			runner := NewNativeRunner(NativeConfig{
				Config:        LogicalConfig{Mode: ModeNative, InstanceID: "agent-01", Workspace: workspace},
				Executable:    "local-agent-host",
				SlotDirectory: createNativeSlotDirectory(t, "agent-01"),
			}, executor)
			if err := runner.Start(context.Background()); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			err := test.action(runner, test.process)
			if !errors.Is(err, test.wantError) {
				t.Fatalf("action error = %v, want %v", err, test.wantError)
			}
			waitForState(t, runner, test.wantState)
			if got := test.process.killCalls(); got != test.wantKills {
				t.Fatalf("Kill calls = %d, want %d", got, test.wantKills)
			}
		})
	}
}

func TestDockerRunnerValidate(t *testing.T) {
	workspace := t.TempDir()
	composeFile := writeTestFile(t, workspace, "compose.yaml", 0o644)
	composeOverride := writeTestFile(t, workspace, "compose.connector.yaml", 0o644)
	environmentFile := writeTestFile(t, workspace, ".env.agent-01", 0o600)
	base := DockerConfig{
		Config:          LogicalConfig{Mode: ModeDocker, InstanceID: "agent-01", Workspace: workspace},
		ComposeFile:     composeFile,
		ComposeOverride: composeOverride,
		EnvironmentFile: environmentFile,
		Service:         "agent-host",
	}

	tests := []struct {
		name      string
		mutate    func(*DockerConfig)
		executor  *fakeExecutor
		wantError string
	}{
		{
			name: "valid",
			executor: &fakeExecutor{lookPath: "/usr/bin/docker", runResults: []fakeRunResult{
				{},
				{result: CommandResult{Stdout: "agent-host\n"}},
			}},
		},
		{
			name: "wrong mode",
			mutate: func(config *DockerConfig) {
				config.Config.Mode = ModeNative
			},
			executor:  &fakeExecutor{lookPath: "/usr/bin/docker"},
			wantError: "runner mode",
		},
		{
			name: "relative compose file",
			mutate: func(config *DockerConfig) {
				config.ComposeFile = "compose.yaml"
			},
			executor:  &fakeExecutor{lookPath: "/usr/bin/docker"},
			wantError: "absolute path",
		},
		{
			name: "relative compose override",
			mutate: func(config *DockerConfig) {
				config.ComposeOverride = "compose.connector.yaml"
			},
			executor:  &fakeExecutor{lookPath: "/usr/bin/docker"},
			wantError: "override file must be an absolute path",
		},
		{
			name: "compose override is not regular",
			mutate: func(config *DockerConfig) {
				config.ComposeOverride = workspace
			},
			executor:  &fakeExecutor{lookPath: "/usr/bin/docker"},
			wantError: "override file must be a regular file",
		},
		{
			name: "bad service",
			mutate: func(config *DockerConfig) {
				config.Service = "bad service"
			},
			executor:  &fakeExecutor{lookPath: "/usr/bin/docker"},
			wantError: "service",
		},
		{
			name: "non-positive timeout",
			mutate: func(config *DockerConfig) {
				config.StopTimeout = -time.Second
			},
			executor:  &fakeExecutor{lookPath: "/usr/bin/docker"},
			wantError: "timeout must be positive",
		},
		{
			name:      "compose unavailable",
			executor:  &fakeExecutor{lookPath: "/usr/bin/docker", runResults: []fakeRunResult{{err: errors.New("no compose")}}},
			wantError: "validate Docker Compose configuration",
		},
		{
			name: "missing service",
			executor: &fakeExecutor{lookPath: "/usr/bin/docker", runResults: []fakeRunResult{
				{},
				{result: CommandResult{Stdout: "another-service\n"}},
			}},
			wantError: "is not defined",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := base
			if test.mutate != nil {
				test.mutate(&config)
			}
			err := NewDockerRunner(config, test.executor).Validate(context.Background())
			assertErrorContains(t, err, test.wantError)
		})
	}
}

func TestDockerRunnerRejectsExposedEnvironmentFile(t *testing.T) {
	workspace := t.TempDir()
	composeFile := writeTestFile(t, workspace, "compose.yaml", 0o644)
	environmentFile := writeTestFile(t, workspace, ".env.agent-01", 0o644)
	runner := NewDockerRunner(DockerConfig{
		Config:          LogicalConfig{Mode: ModeDocker, InstanceID: "agent-01", Workspace: workspace},
		ComposeFile:     composeFile,
		EnvironmentFile: environmentFile,
		Service:         "agent-host",
	}, &fakeExecutor{lookPath: "/usr/bin/docker"})

	err := runner.Validate(context.Background())
	assertErrorContains(t, err, "must not be accessible by group or other users")
}

func TestDockerRunnerRejectsMutableOrLinkedComposeConfiguration(t *testing.T) {
	t.Run("writable file", func(t *testing.T) {
		workspace := t.TempDir()
		composeFile := writeTestFile(t, workspace, "compose.yaml", 0o664)
		runner := NewDockerRunner(DockerConfig{
			Config:      LogicalConfig{Mode: ModeDocker, InstanceID: "agent-01", Workspace: workspace},
			ComposeFile: composeFile,
			Service:     "agent-host",
		}, &fakeExecutor{lookPath: "/usr/bin/docker"})

		assertErrorContains(t, runner.Validate(context.Background()), "must not be writable by group")
	})

	t.Run("symbolic link", func(t *testing.T) {
		workspace := t.TempDir()
		target := writeTestFile(t, workspace, "compose-target.yaml", 0o644)
		composeFile := filepath.Join(workspace, "compose.yaml")
		if err := os.Symlink(target, composeFile); err != nil {
			t.Skipf("symbolic links unavailable: %v", err)
		}
		runner := NewDockerRunner(DockerConfig{
			Config:      LogicalConfig{Mode: ModeDocker, InstanceID: "agent-01", Workspace: workspace},
			ComposeFile: composeFile,
			Service:     "agent-host",
		}, &fakeExecutor{lookPath: "/usr/bin/docker"})

		assertErrorContains(t, runner.Validate(context.Background()), "must not be a symbolic link")
	})

	t.Run("writable override", func(t *testing.T) {
		workspace := t.TempDir()
		runner := NewDockerRunner(DockerConfig{
			Config:          LogicalConfig{Mode: ModeDocker, InstanceID: "agent-01", Workspace: workspace},
			ComposeFile:     writeTestFile(t, workspace, "compose.yaml", 0o644),
			ComposeOverride: writeTestFile(t, workspace, "compose.connector.yaml", 0o664),
			Service:         "agent-host",
		}, &fakeExecutor{lookPath: "/usr/bin/docker"})

		assertErrorContains(t, runner.Validate(context.Background()), "override file must not be writable by group")
	})

	t.Run("symbolic link override", func(t *testing.T) {
		workspace := t.TempDir()
		target := writeTestFile(t, workspace, "compose-target.yaml", 0o644)
		override := filepath.Join(workspace, "compose.connector.yaml")
		if err := os.Symlink(target, override); err != nil {
			t.Skipf("symbolic links unavailable: %v", err)
		}
		runner := NewDockerRunner(DockerConfig{
			Config:          LogicalConfig{Mode: ModeDocker, InstanceID: "agent-01", Workspace: workspace},
			ComposeFile:     writeTestFile(t, workspace, "compose.yaml", 0o644),
			ComposeOverride: override,
			Service:         "agent-host",
		}, &fakeExecutor{lookPath: "/usr/bin/docker"})

		assertErrorContains(t, runner.Validate(context.Background()), "override file must not be a symbolic link")
	})

	t.Run("writable parent", func(t *testing.T) {
		root := t.TempDir()
		workspace := filepath.Join(root, "writable")
		if err := os.Mkdir(workspace, 0o770); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(workspace, 0o770); err != nil {
			t.Fatal(err)
		}
		composeFile := writeTestFile(t, workspace, "compose.yaml", 0o644)
		runner := NewDockerRunner(DockerConfig{
			Config:      LogicalConfig{Mode: ModeDocker, InstanceID: "agent-01", Workspace: workspace},
			ComposeFile: composeFile,
			Service:     "agent-host",
		}, &fakeExecutor{lookPath: "/usr/bin/docker"})

		assertErrorContains(t, runner.Validate(context.Background()), "parent directory")
	})
}

func TestDockerRunnerAllowsStickyTemporaryAncestor(t *testing.T) {
	workspace := t.TempDir()
	stickyDirectory := filepath.Join(workspace, "sticky")
	if err := os.Mkdir(stickyDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stickyDirectory, os.ModeSticky|0o777); err != nil {
		t.Skipf("sticky directories unavailable: %v", err)
	}
	info, err := os.Stat(stickyDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSticky == 0 {
		t.Skip("filesystem did not preserve the sticky bit")
	}
	composeFile := writeTestFile(t, stickyDirectory, "compose.yaml", 0o644)
	runner := NewDockerRunner(DockerConfig{
		Config:      LogicalConfig{Mode: ModeDocker, InstanceID: "agent-01", Workspace: workspace},
		ComposeFile: composeFile,
		Service:     "agent-host",
	}, &fakeExecutor{lookPath: "/usr/bin/docker"})

	if _, err := runner.Status(context.Background()); err != nil {
		t.Fatalf("secure file below sticky temporary directory rejected: %v", err)
	}
}

func TestDockerRunnerScrubsAmbientEnvironmentAndBindsSlot(t *testing.T) {
	workspace := t.TempDir()
	composeFile := writeTestFile(t, workspace, "compose.yaml", 0o644)
	t.Setenv("DOCKER_HOST", "unix:///private/docker.sock")
	t.Setenv("OPENAI_API_KEY", "must-not-reach-compose")
	t.Setenv("AGENT_HOST_BEARER_TOKEN", "must-not-reach-compose")
	t.Setenv("AGENT_HOST_INSTANCE_ID", "wrong-slot")
	t.Setenv("AGENT_WORKSPACE", "/wrong/workspace")
	t.Setenv("COMPOSE_PROJECT_NAME", "wrong-project")
	executor := &fakeExecutor{lookPath: "/usr/bin/docker"}
	runner := NewDockerRunner(DockerConfig{
		Config:      LogicalConfig{Mode: ModeDocker, InstanceID: "agent-01", Workspace: workspace},
		ComposeFile: composeFile,
		Service:     "agent-host",
	}, executor)

	if _, err := runner.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	commands := executor.runCommands()
	if len(commands) != 1 {
		t.Fatalf("commands = %d, want 1", len(commands))
	}
	environment := environmentByName(commands[0].Environment)
	if got := environment["DOCKER_HOST"]; got != "unix:///private/docker.sock" {
		t.Fatalf("DOCKER_HOST = %q", got)
	}
	for _, forbidden := range []string{"OPENAI_API_KEY", "AGENT_HOST_BEARER_TOKEN", "COMPOSE_PROJECT_NAME"} {
		if _, found := environment[forbidden]; found {
			t.Fatalf("forbidden environment variable %s reached Docker", forbidden)
		}
	}
	canonicalWorkspace := mustEvalSymlinks(t, workspace)
	if got := environment["AGENT_HOST_INSTANCE_ID"]; got != "agent-01" {
		t.Fatalf("AGENT_HOST_INSTANCE_ID = %q", got)
	}
	if got := environment["AGENT_WORKSPACE"]; got != canonicalWorkspace {
		t.Fatalf("AGENT_WORKSPACE = %q, want %q", got, canonicalWorkspace)
	}
	if got := environment["AGENT_HOST_WORKSPACE"]; got != canonicalWorkspace {
		t.Fatalf("AGENT_HOST_WORKSPACE = %q, want %q", got, canonicalWorkspace)
	}
	wantArguments := []string{
		"compose", "--project-name", "agent-01",
		"--file", mustEvalSymlinks(t, composeFile),
		"ps", "--all", "--quiet", "agent-host",
	}
	if !reflect.DeepEqual(commands[0].Arguments, wantArguments) {
		t.Fatalf("Docker arguments = %#v, want %#v", commands[0].Arguments, wantArguments)
	}
}

func TestDockerRunnerLifecycleCommands(t *testing.T) {
	workspace := t.TempDir()
	composeFile := writeTestFile(t, workspace, "compose.yaml", 0o644)
	composeOverride := writeTestFile(t, workspace, "compose.connector.yaml", 0o644)
	environmentFile := writeTestFile(t, workspace, ".env.agent-01", 0o600)
	executor := &fakeExecutor{
		lookPath: "/usr/bin/docker",
		runResults: []fakeRunResult{
			{},
			{result: CommandResult{Stdout: "agent-host\n"}},
			{},
			{},
			{result: CommandResult{Stdout: "abcdef123456\n"}},
			{result: CommandResult{Stdout: "running 0\n"}},
		},
	}
	runner := NewDockerRunner(DockerConfig{
		Config:          LogicalConfig{Mode: ModeDocker, InstanceID: "agent-01", Workspace: workspace},
		ComposeFile:     composeFile,
		ComposeOverride: composeOverride,
		EnvironmentFile: environmentFile,
		Service:         "agent-host",
		StopTimeout:     1500 * time.Millisecond,
	}, executor)

	if err := runner.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := runner.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	status, err := runner.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.State != StateRunning {
		t.Fatalf("Status().State = %q, want %q", status.State, StateRunning)
	}

	base := []string{
		"compose", "--project-name", "agent-01",
		"--file", mustEvalSymlinks(t, composeFile),
		"--file", mustEvalSymlinks(t, composeOverride),
		"--env-file", mustEvalSymlinks(t, environmentFile),
	}
	wantArguments := [][]string{
		append(cloneStrings(base), "config", "--quiet"),
		append(cloneStrings(base), "config", "--services"),
		append(cloneStrings(base), "up", "--detach", "--no-build", "--no-deps", "agent-host"),
		append(cloneStrings(base), "stop", "--timeout", "2", "agent-host"),
		append(cloneStrings(base), "ps", "--all", "--quiet", "agent-host"),
		{"inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", "abcdef123456"},
	}
	commands := executor.runCommands()
	if len(commands) != len(wantArguments) {
		t.Fatalf("Run commands = %d, want %d", len(commands), len(wantArguments))
	}
	for index := range wantArguments {
		if commands[index].Path != "/usr/bin/docker" || !reflect.DeepEqual(commands[index].Arguments, wantArguments[index]) {
			t.Errorf("Run command %d = %#v, want path /usr/bin/docker and args %#v", index, commands[index], wantArguments[index])
		}
	}
}

func TestDockerRunnerStatus(t *testing.T) {
	tests := []struct {
		name          string
		psResult      fakeRunResult
		inspectResult fakeRunResult
		wantState     State
		wantError     string
	}{
		{name: "stopped", wantState: StateStopped},
		{
			name:          "running",
			psResult:      fakeRunResult{result: CommandResult{Stdout: "abcdef123456\n"}},
			inspectResult: fakeRunResult{result: CommandResult{Stdout: "running 0\n"}},
			wantState:     StateRunning,
		},
		{
			name:          "failed",
			psResult:      fakeRunResult{result: CommandResult{Stdout: "abcdef123456\n"}},
			inspectResult: fakeRunResult{result: CommandResult{Stdout: "exited 17\n"}},
			wantState:     StateFailed,
		},
		{
			name:          "restarting",
			psResult:      fakeRunResult{result: CommandResult{Stdout: "abcdef123456\n"}},
			inspectResult: fakeRunResult{result: CommandResult{Stdout: "restarting 1\n"}},
			wantState:     StateStarting,
		},
		{
			name:      "probe failure",
			psResult:  fakeRunResult{err: errors.New("probe failed")},
			wantState: StateUnknown,
			wantError: "inspect Docker runner",
		},
		{
			name:          "malformed inspect output",
			psResult:      fakeRunResult{result: CommandResult{Stdout: "abcdef123456\n"}},
			inspectResult: fakeRunResult{result: CommandResult{Stdout: "unexpected\n"}},
			wantState:     StateUnknown,
			wantError:     "unexpected Docker inspect result",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			workspace := t.TempDir()
			runResults := []fakeRunResult{test.psResult}
			if strings.TrimSpace(test.psResult.result.Stdout) != "" {
				runResults = append(runResults, test.inspectResult)
			}
			runner := NewDockerRunner(DockerConfig{
				Config:      LogicalConfig{Mode: ModeDocker, InstanceID: "agent-01", Workspace: workspace},
				ComposeFile: writeTestFile(t, workspace, "compose.yaml", 0o644),
				Service:     "agent-host",
			}, &fakeExecutor{lookPath: "/usr/bin/docker", runResults: runResults})
			status, err := runner.Status(context.Background())
			assertErrorContains(t, err, test.wantError)
			if status.State != test.wantState {
				t.Fatalf("Status().State = %q, want %q", status.State, test.wantState)
			}
		})
	}
}

type fakeRunResult struct {
	result CommandResult
	err    error
}

type fakeExecutor struct {
	mu           sync.Mutex
	lookPath     string
	lookPathErr  error
	runResults   []fakeRunResult
	runs         []Command
	starts       []Command
	startProcess Process
	startErr     error
}

func (e *fakeExecutor) LookPath(string) (string, error) {
	return e.lookPath, e.lookPathErr
}

func (e *fakeExecutor) Run(_ context.Context, command Command) (CommandResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.runs = append(e.runs, cloneCommand(command))
	if len(e.runResults) == 0 {
		return CommandResult{}, nil
	}
	result := e.runResults[0]
	e.runResults = e.runResults[1:]
	return result.result, result.err
}

func (e *fakeExecutor) Start(_ context.Context, command Command) (Process, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.starts = append(e.starts, cloneCommand(command))
	return e.startProcess, e.startErr
}

func (e *fakeExecutor) runCommands() []Command {
	e.mu.Lock()
	defer e.mu.Unlock()
	commands := make([]Command, len(e.runs))
	for index := range e.runs {
		commands[index] = cloneCommand(e.runs[index])
	}
	return commands
}

func (e *fakeExecutor) startCommands() []Command {
	e.mu.Lock()
	defer e.mu.Unlock()
	commands := make([]Command, len(e.starts))
	for index := range e.starts {
		commands[index] = cloneCommand(e.starts[index])
	}
	return commands
}

func cloneCommand(command Command) Command {
	command.Arguments = cloneStrings(command.Arguments)
	command.Environment = cloneStrings(command.Environment)
	return command
}

type fakeProcess struct {
	mu                 sync.Mutex
	done               chan struct{}
	once               sync.Once
	err                error
	autoFinishOnStop   bool
	terminateCallCount int
	killCallCount      int
}

func newFakeProcess(autoFinishOnStop bool) *fakeProcess {
	return &fakeProcess{done: make(chan struct{}), autoFinishOnStop: autoFinishOnStop}
}

func (p *fakeProcess) Done() <-chan struct{} {
	return p.done
}

func (p *fakeProcess) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *fakeProcess) Terminate() error {
	p.mu.Lock()
	p.terminateCallCount++
	autoFinish := p.autoFinishOnStop
	p.mu.Unlock()
	if autoFinish {
		p.finish(nil)
	}
	return nil
}

func (p *fakeProcess) Kill() error {
	p.mu.Lock()
	p.killCallCount++
	p.mu.Unlock()
	return nil
}

func (p *fakeProcess) finish(err error) {
	p.once.Do(func() {
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
		close(p.done)
	})
}

func (p *fakeProcess) terminateCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.terminateCallCount
}

func (p *fakeProcess) killCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.killCallCount
}

func writeTestFile(t *testing.T, directory, name string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, []byte("test"), mode); err != nil {
		t.Fatalf("write test file: %v", err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod test file: %v", err)
	}
	return path
}

func createNativeSlotDirectory(t *testing.T, instanceID string) string {
	t.Helper()
	directory := filepath.Join(t.TempDir(), instanceID)
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatalf("create native slot directory: %v", err)
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatalf("protect native slot directory: %v", err)
	}
	for _, name := range []string{"codex", "claude"} {
		path := filepath.Join(directory, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatalf("create native %s directory: %v", name, err)
		}
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatalf("protect native %s directory: %v", name, err)
		}
	}
	return directory
}

func mustEvalSymlinks(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("resolve %s: %v", path, err)
	}
	return filepath.Clean(resolved)
}

func environmentByName(environment []string) map[string]string {
	result := make(map[string]string, len(environment))
	for _, entry := range environment {
		name, value, _ := strings.Cut(entry, "=")
		result[name] = value
	}
	return result
}

func assertErrorContains(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" {
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want containing %q", err, want)
	}
}

func waitForState(t *testing.T, runner Runner, want State) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		status, err := runner.Status(context.Background())
		if err != nil {
			t.Fatalf("Status() error = %v", err)
		}
		if status.State == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	status, _ := runner.Status(context.Background())
	t.Fatalf("Status().State = %q, want %q", status.State, want)
}
