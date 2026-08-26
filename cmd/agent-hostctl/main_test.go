package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestDoctorValidatesNativeRunnerWithoutStartingIt(t *testing.T) {
	workspace := t.TempDir()
	slotDirectory := makeNativeSlot(t, "agent-01")
	executor := &fakeExecutor{resolvedPath: "/resolved/local-agent-host"}
	stdout := &bytes.Buffer{}

	err := execute(context.Background(), []string{
		"doctor",
		"--mode", "native",
		"--instance-id", "agent-01",
		"--workspace", workspace,
		"--slot-directory", slotDirectory,
	}, testDependencies(t, workspace, executor, stdout))
	if err != nil {
		t.Fatalf("execute() error = %v", err)
	}
	if got := len(executor.startCommands()); got != 0 {
		t.Fatalf("started commands = %d, want 0", got)
	}
	if got := stdout.String(); !strings.Contains(got, "runner valid: mode=native instance=agent-01 state=stopped") {
		t.Fatalf("stdout = %q", got)
	}
	if got := stdout.String(); !strings.Contains(got, "execution profiles: advertised and validated by each runtime Agent Card") {
		t.Fatalf("stdout does not describe authoritative profiles: %q", got)
	}
}

func TestRunSupervisesNativeRunnerAndStopsOnContextCancellation(t *testing.T) {
	workspace := t.TempDir()
	slotDirectory := makeNativeSlot(t, "agent-01")
	tokenFile := writeFile(t, slotDirectory, "bearer-token", 0o600)
	connectorTokenFile := writeFile(t, slotDirectory, "connector-token", 0o600)
	process := newFakeProcess()
	ctx, cancel := context.WithCancel(context.Background())
	executor := &fakeExecutor{
		resolvedPath: "/resolved/local-agent-host",
		process:      process,
		onStart:      cancel,
	}
	stdout := &bytes.Buffer{}
	deps := testDependencies(t, workspace, executor, stdout)
	values := map[string]string{
		"PATH":                                   "/usr/bin",
		"HOME":                                   "/Users/example",
		"AGENT_HOST_BEARER_TOKEN_FILE":           tokenFile,
		"AGENT_HOST_CONNECTOR_CLUSTER_ID":        "cluster-1",
		"AGENT_HOST_CONNECTOR_CONTROL_PLANE_URL": "https://control.example.test/api",
		"AGENT_HOST_CONNECTOR_ENDPOINT":          "https://gateway.example.test/external-agent",
		"AGENT_HOST_CONNECTOR_DEVICE_ID":         "device-1",
		"AGENT_HOST_CONNECTOR_SLOT_ID":           "agent-01",
		"AGENT_HOST_CONNECTOR_MAX_CONCURRENCY":   "1",
		"AGENT_HOST_CONNECTOR_TOKEN_FILE":        connectorTokenFile,
	}
	deps.lookupEnv = func(name string) (string, bool) {
		switch name {
		case "AGENT_HOST_BEARER_TOKEN", "BRIDGE_BEARER_TOKEN", "AGENT_HOST_CONNECTOR_TOKEN",
			"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN",
			"AGENT_HOST_STATE_FILE", "BRIDGE_STATE_FILE", "CODEX_HOME", "CLAUDE_CONFIG_DIR":
			t.Errorf("native environment attempted to read forbidden or runner-managed variable %q", name)
		}
		value, ok := values[name]
		return value, ok
	}

	err := execute(ctx, []string{
		"run",
		"--mode", "native",
		"--instance-id", "agent-01",
		"--workspace", workspace,
		"--slot-directory", slotDirectory,
	}, deps)
	if err != nil {
		t.Fatalf("execute() error = %v", err)
	}
	if got := process.terminateCalls(); got != 1 {
		t.Fatalf("Terminate() calls = %d, want 1", got)
	}
	commands := executor.startCommands()
	if len(commands) != 1 {
		t.Fatalf("started commands = %d, want 1", len(commands))
	}
	canonicalWorkspace := canonicalPath(t, workspace)
	canonicalSlot := canonicalPath(t, slotDirectory)
	wantEnvironment := []string{
		"HOME=/Users/example",
		"PATH=/usr/bin",
		"AGENT_HOST_BEARER_TOKEN_FILE=" + canonicalPath(t, tokenFile),
		"AGENT_HOST_CONNECTOR_CLUSTER_ID=cluster-1",
		"AGENT_HOST_CONNECTOR_CONTROL_PLANE_URL=https://control.example.test/api",
		"AGENT_HOST_CONNECTOR_ENDPOINT=https://gateway.example.test/external-agent",
		"AGENT_HOST_CONNECTOR_DEVICE_ID=device-1",
		"AGENT_HOST_CONNECTOR_SLOT_ID=agent-01",
		"AGENT_HOST_CONNECTOR_MAX_CONCURRENCY=1",
		"AGENT_HOST_CONNECTOR_TOKEN_FILE=" + canonicalPath(t, connectorTokenFile),
		"AGENT_HOST_INSTANCE_ID=agent-01",
		"AGENT_HOST_WORKSPACE=" + canonicalWorkspace,
		"AGENT_HOST_STATE_FILE=" + filepath.Join(canonicalSlot, "sessions.json"),
		"CODEX_HOME=" + filepath.Join(canonicalSlot, "codex"),
		"CLAUDE_CONFIG_DIR=" + filepath.Join(canonicalSlot, "claude"),
	}
	if !reflect.DeepEqual(commands[0].Environment, wantEnvironment) {
		t.Fatalf("environment = %#v, want %#v", commands[0].Environment, wantEnvironment)
	}
	if got := stdout.String(); !strings.Contains(got, "runner started attached") || !strings.Contains(got, "runner stopped") {
		t.Fatalf("stdout = %q", got)
	}
}

func TestRunStartsDockerRunnerDetachedAndReportsRunning(t *testing.T) {
	workspace := t.TempDir()
	composeFile := writeFile(t, workspace, "compose.yaml", 0o644)
	composeOverride := writeFile(t, workspace, "compose.connector.yaml", 0o644)
	environmentFile := writeFile(t, workspace, ".env.agent-01", 0o600)
	executor := &fakeExecutor{
		resolvedPath: "/usr/bin/docker",
		runResults: []fakeRunResult{
			{},
			{result: runner.CommandResult{Stdout: "agent-host\n"}},
			{},
			{result: runner.CommandResult{Stdout: "abcdef123456\n"}},
			{result: runner.CommandResult{Stdout: "running 0\n"}},
		},
	}
	stdout := &bytes.Buffer{}

	err := execute(context.Background(), []string{
		"run",
		"--mode", "docker",
		"--instance-id", "agent-01",
		"--workspace", workspace,
		"--compose-file", composeFile,
		"--compose-override", composeOverride,
		"--env-file", environmentFile,
	}, testDependencies(t, workspace, executor, stdout))
	if err != nil {
		t.Fatalf("execute() error = %v", err)
	}
	commands := executor.runCommands()
	if len(commands) != 5 {
		t.Fatalf("run commands = %d, want 5", len(commands))
	}
	wantBase := []string{
		"compose", "--project-name", "agent-01",
		"--file", canonicalPath(t, composeFile),
		"--file", canonicalPath(t, composeOverride),
		"--env-file", canonicalPath(t, environmentFile),
	}
	if !reflect.DeepEqual(commands[0].Arguments, append(append([]string{}, wantBase...), "config", "--quiet")) {
		t.Fatalf("validate arguments = %#v", commands[0].Arguments)
	}
	if !reflect.DeepEqual(commands[1].Arguments, append(append([]string{}, wantBase...), "config", "--services")) {
		t.Fatalf("service arguments = %#v", commands[1].Arguments)
	}
	if !reflect.DeepEqual(commands[2].Arguments, append(append([]string{}, wantBase...), "up", "--detach", "--no-build", "--no-deps", "agent-host")) {
		t.Fatalf("start arguments = %#v", commands[2].Arguments)
	}
	if !reflect.DeepEqual(commands[3].Arguments, append(append([]string{}, wantBase...), "ps", "--all", "--quiet", "agent-host")) {
		t.Fatalf("status arguments = %#v", commands[3].Arguments)
	}
	wantInspect := []string{"inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", "abcdef123456"}
	if !reflect.DeepEqual(commands[4].Arguments, wantInspect) {
		t.Fatalf("inspect arguments = %#v", commands[4].Arguments)
	}
	if got := stdout.String(); !strings.Contains(got, "runner started detached: mode=docker instance=agent-01 state=running") {
		t.Fatalf("stdout = %q", got)
	}
}

func TestRunDoesNotClaimStoppedDockerRunnerStarted(t *testing.T) {
	workspace := t.TempDir()
	composeFile := writeFile(t, workspace, "compose.yaml", 0o644)
	executor := &fakeExecutor{
		resolvedPath: "/usr/bin/docker",
		runResults: []fakeRunResult{
			{},
			{result: runner.CommandResult{Stdout: "agent-host\n"}},
			{},
			{},
		},
	}
	stdout := &bytes.Buffer{}

	err := execute(context.Background(), []string{
		"run",
		"--mode", "docker",
		"--instance-id", "agent-01",
		"--workspace", workspace,
		"--compose-file", composeFile,
	}, testDependencies(t, workspace, executor, stdout))
	if err == nil || !strings.Contains(err.Error(), "did not reach running state: stopped") {
		t.Fatalf("execute() error = %v", err)
	}
	if got := stdout.String(); strings.Contains(got, "started detached") {
		t.Fatalf("stdout falsely reports a running slot: %q", got)
	}
}

func TestDoctorReportsStoppedDockerSlot(t *testing.T) {
	workspace := t.TempDir()
	composeFile := writeFile(t, workspace, "compose.yaml", 0o644)
	executor := &fakeExecutor{
		resolvedPath: "/usr/bin/docker",
		runResults: []fakeRunResult{
			{},
			{result: runner.CommandResult{Stdout: "agent-host\n"}},
			{},
		},
	}
	stdout := &bytes.Buffer{}

	err := execute(context.Background(), []string{
		"doctor",
		"--mode", "docker",
		"--workspace", workspace,
		"--compose-file", composeFile,
	}, testDependencies(t, workspace, executor, stdout))
	if err != nil {
		t.Fatalf("execute() error = %v", err)
	}
	if got := stdout.String(); !strings.Contains(got, "runner valid: mode=docker instance=local state=stopped") {
		t.Fatalf("stdout = %q", got)
	}
}

func TestCLIRejectsUnknownModeAndUnexpectedArguments(t *testing.T) {
	workspace := t.TempDir()
	deps := testDependencies(t, workspace, &fakeExecutor{}, &bytes.Buffer{})

	err := execute(context.Background(), []string{"doctor", "--mode", "remote"}, deps)
	if !errors.Is(err, errUsage) || !strings.Contains(err.Error(), "mode must be") {
		t.Fatalf("unknown mode error = %v", err)
	}
	err = execute(context.Background(), []string{"run", "extra"}, deps)
	if !errors.Is(err, errUsage) || !strings.Contains(err.Error(), "unexpected positional arguments") {
		t.Fatalf("positional argument error = %v", err)
	}
}

func testDependencies(t *testing.T, workingDirectory string, executor runner.Executor, stdout io.Writer) dependencies {
	t.Helper()
	return dependencies{
		executor: executor,
		stdout:   stdout,
		stderr:   &bytes.Buffer{},
		workingDirectory: func() (string, error) {
			return workingDirectory, nil
		},
		lookupEnv: func(string) (string, bool) {
			return "", false
		},
		pollInterval: time.Millisecond,
		stopTimeout:  time.Second,
	}
}

type fakeRunResult struct {
	result runner.CommandResult
	err    error
}

type fakeExecutor struct {
	mu           sync.Mutex
	resolvedPath string
	lookPathErr  error
	process      *fakeProcess
	onStart      func()
	runResults   []fakeRunResult
	runs         []runner.Command
	starts       []runner.Command
}

func (e *fakeExecutor) LookPath(string) (string, error) {
	if e.lookPathErr != nil {
		return "", e.lookPathErr
	}
	return e.resolvedPath, nil
}

func (e *fakeExecutor) Run(_ context.Context, command runner.Command) (runner.CommandResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.runs = append(e.runs, command)
	if len(e.runResults) == 0 {
		return runner.CommandResult{}, nil
	}
	result := e.runResults[0]
	e.runResults = e.runResults[1:]
	return result.result, result.err
}

func (e *fakeExecutor) Start(_ context.Context, command runner.Command) (runner.Process, error) {
	e.mu.Lock()
	e.starts = append(e.starts, command)
	process := e.process
	onStart := e.onStart
	e.mu.Unlock()
	if onStart != nil {
		onStart()
	}
	if process == nil {
		process = newFakeProcess()
	}
	return process, nil
}

func (e *fakeExecutor) runCommands() []runner.Command {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]runner.Command(nil), e.runs...)
}

func (e *fakeExecutor) startCommands() []runner.Command {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]runner.Command(nil), e.starts...)
}

type fakeProcess struct {
	done       chan struct{}
	once       sync.Once
	mu         sync.Mutex
	err        error
	terminates int
	kills      int
}

func newFakeProcess() *fakeProcess {
	return &fakeProcess{done: make(chan struct{})}
}

func (p *fakeProcess) Done() <-chan struct{} { return p.done }

func (p *fakeProcess) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *fakeProcess) Terminate() error {
	p.mu.Lock()
	p.terminates++
	p.mu.Unlock()
	p.finish(nil)
	return nil
}

func (p *fakeProcess) Kill() error {
	p.mu.Lock()
	p.kills++
	p.mu.Unlock()
	p.finish(errors.New("killed"))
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
	return p.terminates
}

func writeFile(t *testing.T, directory, name string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, []byte("test"), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func makeNativeSlot(t *testing.T, instanceID string) string {
	t.Helper()
	root := t.TempDir()
	slotDirectory := filepath.Join(root, instanceID)
	for _, directory := range []string{
		slotDirectory,
		filepath.Join(slotDirectory, "codex"),
		filepath.Join(slotDirectory, "claude"),
	} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return slotDirectory
}

func canonicalPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}
