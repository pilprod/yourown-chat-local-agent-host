//go:build darwin || linux

package managedproviderlogin

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestLoginCodexUsesExactOwnerExecutableArgvHomeEnvironmentAndStreams(t *testing.T) {
	request, executable := preparedRequest(t, materialize.ProviderCodex)
	request.DeviceAuth = true
	stdin := strings.NewReader("interactive-input")
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	request.Streams = Streams{Stdin: stdin, Stdout: stdout, Stderr: stderr}
	caFile := filepath.Join(filepath.Dir(executable), "corporate-ca.pem")
	if err := os.WriteFile(caFile, []byte("test-ca"), 0o600); err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{
		"TERM": "xterm-test", "LANG": "en_US.UTF-8", "CODEX_CA_CERTIFICATE": caFile,
		"OPENAI_API_KEY": "must-not-leak", "ANTHROPIC_API_KEY": "must-not-leak",
		"CODEX_ACCESS_TOKEN": "must-not-leak", "CLAUDE_CODE_OAUTH_TOKEN": "must-not-leak",
		"AGENT_HOST_BEARER_TOKEN": "must-not-leak", "BRIDGE_BEARER_TOKEN": "must-not-leak",
		"KAGENT_CONFIG_JSON": "must-not-leak", "YOUROWN_CHAT_MANAGED_ACTIVATION": "must-not-leak",
		"PATH": "/must/not/be/inherited",
	}
	process := completedProcess(nil)
	executor := &recordingExecutor{lookPath: executable, process: process}

	if err := Login(context.Background(), request, Dependencies{Executor: executor, LookupEnv: mapLookup(environment)}); err != nil {
		t.Fatal(err)
	}
	commands := executor.commands()
	if len(commands) != 1 {
		t.Fatalf("Start calls = %d", len(commands))
	}
	command := commands[0]
	slot := request.BoundPlan.Slots[0]
	wantEnvironment := []string{
		"TERM=xterm-test", "LANG=en_US.UTF-8", "CODEX_CA_CERTIFICATE=" + caFile,
		"HOME=" + filepath.Join(slot.SlotDirectory, "home"),
		"TMPDIR=" + filepath.Join(slot.SlotDirectory, "home"),
		"TMP=" + filepath.Join(slot.SlotDirectory, "home"),
		"TEMP=" + filepath.Join(slot.SlotDirectory, "home"),
		"DISABLE_AUTOUPDATER=1", "CODEX_HOME=" + slot.ProviderHome,
	}
	if command.Path != executable || !reflect.DeepEqual(command.Arguments, []string{"login", "--config", codexFileCredentialStoreOverride, "--device-auth"}) ||
		command.Directory != filepath.Join(slot.SlotDirectory, "home") || !reflect.DeepEqual(command.Environment, wantEnvironment) {
		t.Fatalf("command = path %q argv %#v dir %q env %#v", command.Path, command.Arguments, command.Directory, command.Environment)
	}
	if command.Stdin != stdin || command.Stdout != stdout || command.Stderr != stderr {
		t.Fatal("interactive streams were not attached directly")
	}
	for _, entry := range command.Environment {
		for _, forbidden := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "CODEX_ACCESS_TOKEN", "OAUTH", "AGENT_HOST", "BRIDGE_", "KAGENT", "YOUROWN_CHAT", "PATH="} {
			if strings.Contains(entry, forbidden) {
				t.Fatalf("secret or managed environment leaked: %q", entry)
			}
		}
	}
}

func TestLoginRejectsExecutableResolutionOutsideExactOwnerPin(t *testing.T) {
	request, executable := preparedRequest(t, materialize.ProviderCodex)
	other := executable + "-other"
	if err := os.WriteFile(other, []byte("other provider"), 0o700); err != nil {
		t.Fatal(err)
	}
	executor := &recordingExecutor{lookPath: other, process: completedProcess(nil)}
	err := Login(context.Background(), request, Dependencies{Executor: executor, LookupEnv: mapLookup(nil)})
	if err == nil || !strings.Contains(err.Error(), "does not match owner runtime policy") {
		t.Fatalf("resolved executable mismatch error = %v", err)
	}
	if len(executor.commands()) != 0 {
		t.Fatal("mismatched executable resolution started a provider")
	}
}

func TestClaudeCredentialIsolationWarningIsDarwinOnly(t *testing.T) {
	warning := claudeCredentialIsolationWarning("darwin", materialize.ProviderClaude)
	if !strings.Contains(warning, "Keychain") || !strings.Contains(warning, "shared") {
		t.Fatalf("Darwin warning = %q", warning)
	}
	if err := emitClaudeCredentialIsolationWarning("darwin", materialize.ProviderClaude, failingWriter{}); !errors.Is(err, ErrLoginFailed) {
		t.Fatalf("failed warning delivery error = %v", err)
	}
	for _, test := range []struct {
		goos     string
		provider materialize.Provider
	}{
		{goos: "linux", provider: materialize.ProviderClaude},
		{goos: "darwin", provider: materialize.ProviderCodex},
	} {
		if got := claudeCredentialIsolationWarning(test.goos, test.provider); got != "" {
			t.Fatalf("warning(%q, %q) = %q", test.goos, test.provider, got)
		}
	}
}

func TestLoginClaudeUsesDocumentedAuthCommandAndSeparateHome(t *testing.T) {
	request, executable := preparedRequest(t, materialize.ProviderClaude)
	stdin := strings.NewReader("")
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	request.Streams = Streams{Stdin: stdin, Stdout: stdout, Stderr: stderr}
	executor := &recordingExecutor{lookPath: executable, process: completedProcess(nil)}

	if err := Login(context.Background(), request, Dependencies{Executor: executor, LookupEnv: mapLookup(map[string]string{
		"CODEX_CA_CERTIFICATE": "/must/not/reach/claude", "CLAUDE_CODE_OAUTH_TOKEN": "must-not-leak",
	})}); err != nil {
		t.Fatal(err)
	}
	command := executor.commands()[0]
	if !reflect.DeepEqual(command.Arguments, []string{"auth", "login"}) {
		t.Fatalf("argv = %#v", command.Arguments)
	}
	if !slices.Contains(command.Environment, "CLAUDE_CONFIG_DIR="+request.BoundPlan.Slots[0].ProviderHome) {
		t.Fatalf("environment = %#v", command.Environment)
	}
	for _, entry := range command.Environment {
		if strings.HasPrefix(entry, "CODEX_") || strings.Contains(entry, "OAUTH") {
			t.Fatalf("Claude login inherited forbidden variable %q", entry)
		}
	}

	request.DeviceAuth = true
	if err := Login(context.Background(), request, Dependencies{Executor: executor, LookupEnv: mapLookup(nil)}); err == nil || !strings.Contains(err.Error(), "Codex") {
		t.Fatalf("Claude device auth error = %v", err)
	}
	if len(executor.commands()) != 1 {
		t.Fatal("rejected Claude device auth started a process")
	}
}

func TestLoginRejectsInvalidSlotDockerAndAmbiguousSlot(t *testing.T) {
	request, executable := preparedRequest(t, materialize.ProviderCodex)
	executor := &recordingExecutor{lookPath: executable, process: completedProcess(nil)}
	deps := Dependencies{Executor: executor, LookupEnv: mapLookup(nil)}

	request.SlotID = "missing-0000"
	if err := Login(context.Background(), request, deps); err == nil || !strings.Contains(err.Error(), "not in the owner-bound plan") {
		t.Fatalf("missing slot error = %v", err)
	}
	request.SlotID = request.BoundPlan.Slots[0].ID
	docker := request.BoundPlan.Slots[0]
	docker.Launcher = runner.ModeDocker
	docker.Native = nil
	docker.Docker = &managedruntimepolicy.BoundDocker{}
	request.BoundPlan.Slots[0] = docker
	if err := Login(context.Background(), request, deps); err == nil || !strings.Contains(err.Error(), "only for an owner-bound native slot") {
		t.Fatalf("Docker slot error = %v", err)
	}
	request, _ = preparedRequest(t, materialize.ProviderCodex)
	request.BoundPlan.Slots = append(request.BoundPlan.Slots, request.BoundPlan.Slots[0])
	if err := Login(context.Background(), request, deps); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous slot error = %v", err)
	}
	if len(executor.commands()) != 0 {
		t.Fatal("invalid slot selection started a provider")
	}
}

func TestLoginRejectsUnsafeHomesExecutableAndAncestry(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, *Request, string)
	}{
		{name: "provider home symlink", mutate: func(t *testing.T, request *Request, _ string) {
			home := request.BoundPlan.Slots[0].ProviderHome
			real := home + "-real"
			if err := os.Rename(home, real); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, home); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "provider home world writable", mutate: func(t *testing.T, request *Request, _ string) {
			if err := os.Chmod(request.BoundPlan.Slots[0].ProviderHome, 0o777); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "slot home group writable", mutate: func(t *testing.T, request *Request, _ string) {
			if err := os.Chmod(filepath.Join(request.BoundPlan.Slots[0].SlotDirectory, "home"), 0o770); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "executable symlink", mutate: func(t *testing.T, _ *Request, executable string) {
			target := executable + "-target"
			if err := os.Rename(executable, target); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, executable); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "executable world writable", mutate: func(t *testing.T, _ *Request, executable string) {
			if err := os.Chmod(executable, 0o777); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "executable ancestry group writable", mutate: func(t *testing.T, _ *Request, executable string) {
			if err := os.Chmod(filepath.Dir(executable), 0o770); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request, executable := preparedRequest(t, materialize.ProviderCodex)
			test.mutate(t, &request, executable)
			executor := &recordingExecutor{lookPath: executable, process: completedProcess(nil)}
			err := Login(context.Background(), request, Dependencies{Executor: executor, LookupEnv: mapLookup(nil)})
			if err == nil {
				t.Fatal("unsafe login unexpectedly succeeded")
			}
			if len(executor.commands()) != 0 {
				t.Fatal("unsafe login started a provider process")
			}
		})
	}
}

func TestOwnershipValidationRejectsForeignHomeAndExecutableAncestor(t *testing.T) {
	foreignUID := uint32(os.Geteuid()) + 1
	home := syntheticFileInfo{mode: os.ModeDir | 0o700, sys: &syscall.Stat_t{Uid: foreignUID}}
	if err := validateOwnerPrivateDirectoryInfo(home, "provider home"); err == nil || !strings.Contains(err.Error(), "current user") {
		t.Fatalf("foreign provider home error = %v", err)
	}
	ancestor := syntheticFileInfo{mode: os.ModeDir | 0o755, sys: &syscall.Stat_t{Uid: foreignUID}}
	if err := validateTrustedParentInfo(ancestor, "provider executable"); err == nil || !strings.Contains(err.Error(), "current user or root") {
		t.Fatalf("foreign executable ancestor error = %v", err)
	}
}

func TestLoginRejectsUnsafeCodexCABeforeStarting(t *testing.T) {
	request, executable := preparedRequest(t, materialize.ProviderCodex)
	executor := &recordingExecutor{lookPath: executable, process: completedProcess(nil)}
	for _, value := range []string{"relative.pem", filepath.Join(filepath.Dir(executable), "missing.pem")} {
		err := Login(context.Background(), request, Dependencies{Executor: executor, LookupEnv: mapLookup(map[string]string{"CODEX_CA_CERTIFICATE": value})})
		if err == nil || len(executor.commands()) != 0 {
			t.Fatalf("unsafe CA %q = error %v commands %d", value, err, len(executor.commands()))
		}
	}
}

func TestLoginDoesNotIncludeProviderOutputOrStartErrorInReturnedError(t *testing.T) {
	request, executable := preparedRequest(t, materialize.ProviderCodex)
	secret := "provider-output-must-not-appear"
	request.Streams.Stdout = bytes.NewBufferString(secret)
	request.Streams.Stderr = bytes.NewBufferString(secret)
	executor := &recordingExecutor{lookPath: executable, process: completedProcess(errors.New(secret))}
	err := Login(context.Background(), request, Dependencies{Executor: executor, LookupEnv: mapLookup(nil)})
	if !errors.Is(err, ErrLoginFailed) || strings.Contains(err.Error(), secret) {
		t.Fatalf("provider exit error = %v", err)
	}
	executor = &recordingExecutor{lookPath: executable, startErr: errors.New(secret)}
	err = Login(context.Background(), request, Dependencies{Executor: executor, LookupEnv: mapLookup(nil)})
	if !errors.Is(err, ErrLoginFailed) || strings.Contains(err.Error(), secret) {
		t.Fatalf("provider start error = %v", err)
	}
}

func TestLoginCancellationTerminatesAndKillsCompleteProcessGroup(t *testing.T) {
	request, executable := preparedRequest(t, materialize.ProviderCodex)
	process := newRecordingProcess(false, true)
	executor := &recordingExecutor{lookPath: executable, process: process}
	ctx, cancel := context.WithCancel(context.Background())
	executor.onStart = cancel
	err := Login(ctx, request, Dependencies{Executor: executor, LookupEnv: mapLookup(nil)})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error = %v", err)
	}
	terminate, kill := process.calls()
	if terminate != 1 || kill != 1 {
		t.Fatalf("process-group calls = terminate %d kill %d", terminate, kill)
	}
}

func TestCancelProcessEscalatesAfterTimeout(t *testing.T) {
	process := newRecordingProcess(false, true)
	if err := cancelProcess(process, 5*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	terminate, kill := process.calls()
	if terminate != 1 || kill != 1 {
		t.Fatalf("process-group calls = terminate %d kill %d", terminate, kill)
	}
}

func TestLoginWithOSExecutorPassesInteractiveStreamsWithoutShellCapture(t *testing.T) {
	request, executable := preparedRequest(t, materialize.ProviderCodex)
	script := "#!/bin/sh\nread input\nprintf 'stdout:%s:%s' \"$1\" \"$input\"\nprintf 'stderr:%s' \"$2\" >&2\n"
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	request.DeviceAuth = true
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	request.Streams = Streams{Stdin: strings.NewReader("owner-input\n"), Stdout: stdout, Stderr: stderr}
	if err := Login(context.Background(), request, Dependencies{Executor: runner.NewOSExecutor(), LookupEnv: mapLookup(nil)}); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "stdout:login:owner-input" || stderr.String() != "stderr:--config" {
		t.Fatalf("direct streams = stdout %q stderr %q", stdout.String(), stderr.String())
	}
}

func preparedRequest(t *testing.T, provider materialize.Provider) (Request, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	slotID := string(provider) + "-native-0000"
	capacityRoot := filepath.Join(base, "capacity")
	slotDirectory := filepath.Join(capacityRoot, "slots", slotID)
	workspace := filepath.Join(capacityRoot, "workspaces", slotID)
	providerHome := filepath.Join(base, "provider-homes", string(provider), slotID)
	trustedBin := filepath.Join(base, "trusted bin")
	executable := filepath.Join(trustedBin, string(provider))
	for _, directory := range []string{slotDirectory, filepath.Join(slotDirectory, "home"), workspace, providerHome, trustedBin} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(executable, []byte("fake provider"), 0o700); err != nil {
		t.Fatal(err)
	}
	bound := managedruntimepolicy.BoundPlan{Slots: []managedruntimepolicy.BoundSlot{{
		ID: slotID, CapacityID: string(provider) + "-native", Ordinal: 0,
		Runtime: provider, Launcher: runner.ModeNative, SlotProfileID: string(provider) + "-native",
		SlotDirectory: slotDirectory, WorkspaceDirectory: workspace, ProviderHome: providerHome,
		Image: "registry.example/client-local@sha256:" + strings.Repeat("a", 64), StopTimeout: 20 * time.Millisecond,
		Native: &managedruntimepolicy.BoundNative{
			RuntimeExecutable: filepath.Join(trustedBin, "client-local"), ProviderExecutable: executable,
			FixedArgs: []string{"managed", "runtime", "serve"}, ListenAddress: "127.0.0.1:18080",
			ReadinessURL: "http://127.0.0.1:18080/readyz",
		},
	}}}
	return Request{BoundPlan: bound, SlotID: slotID, Streams: Streams{
		Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard,
	}}, executable
}

func mapLookup(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

type recordingExecutor struct {
	mu       sync.Mutex
	lookPath string
	process  runner.Process
	startErr error
	onStart  func()
	started  []runner.Command
}

func (executor *recordingExecutor) LookPath(string) (string, error) { return executor.lookPath, nil }
func (*recordingExecutor) Run(context.Context, runner.Command) (runner.CommandResult, error) {
	return runner.CommandResult{}, errors.New("unexpected Run")
}
func (executor *recordingExecutor) Start(_ context.Context, command runner.Command) (runner.Process, error) {
	executor.mu.Lock()
	executor.started = append(executor.started, cloneCommand(command))
	onStart := executor.onStart
	executor.mu.Unlock()
	if onStart != nil {
		onStart()
	}
	if executor.startErr != nil {
		return nil, executor.startErr
	}
	return executor.process, nil
}
func (executor *recordingExecutor) commands() []runner.Command {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	commands := make([]runner.Command, len(executor.started))
	for index, command := range executor.started {
		commands[index] = cloneCommand(command)
	}
	return commands
}
func cloneCommand(command runner.Command) runner.Command {
	command.Arguments = slices.Clone(command.Arguments)
	command.Environment = slices.Clone(command.Environment)
	return command
}

type recordingProcess struct {
	done             chan struct{}
	once             sync.Once
	mu               sync.Mutex
	err              error
	terminateCalls   int
	killCalls        int
	closeOnTerminate bool
	closeOnKill      bool
}

func completedProcess(err error) *recordingProcess {
	process := newRecordingProcess(true, true)
	process.err = err
	process.once.Do(func() { close(process.done) })
	return process
}
func newRecordingProcess(closeOnTerminate, closeOnKill bool) *recordingProcess {
	return &recordingProcess{done: make(chan struct{}), closeOnTerminate: closeOnTerminate, closeOnKill: closeOnKill}
}
func (process *recordingProcess) Done() <-chan struct{} { return process.done }
func (process *recordingProcess) Err() error {
	process.mu.Lock()
	defer process.mu.Unlock()
	return process.err
}
func (process *recordingProcess) Terminate() error {
	process.mu.Lock()
	process.terminateCalls++
	closeProcess := process.closeOnTerminate
	process.mu.Unlock()
	if closeProcess {
		process.once.Do(func() { close(process.done) })
	}
	return nil
}
func (process *recordingProcess) Kill() error {
	process.mu.Lock()
	process.killCalls++
	closeProcess := process.closeOnKill
	process.mu.Unlock()
	if closeProcess {
		process.once.Do(func() { close(process.done) })
	}
	return nil
}
func (process *recordingProcess) calls() (int, int) {
	process.mu.Lock()
	defer process.mu.Unlock()
	return process.terminateCalls, process.killCalls
}

type syntheticFileInfo struct {
	mode os.FileMode
	sys  any
}

func (info syntheticFileInfo) Name() string       { return "synthetic" }
func (info syntheticFileInfo) Size() int64        { return 0 }
func (info syntheticFileInfo) Mode() os.FileMode  { return info.mode }
func (info syntheticFileInfo) ModTime() time.Time { return time.Time{} }
func (info syntheticFileInfo) IsDir() bool        { return info.mode.IsDir() }
func (info syntheticFileInfo) Sys() any           { return info.sys }

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }
