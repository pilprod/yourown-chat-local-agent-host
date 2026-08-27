package managedruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedherder"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

var nativeEnvironmentAllowlist = []string{
	"PATH", "TMPDIR", "TMP", "TEMP", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
}

type nativeLauncher struct {
	config   Config
	executor runner.Executor
	probe    ReadinessProbe
}

type nativeInstance struct {
	process     runner.Process
	stopTimeout time.Duration
	completion  chan struct{}
	complete    sync.Once
	probe       ReadinessProbe
	expectation ReadinessExpectation
	route       runtimeRoute

	mu      sync.Mutex
	stopped bool
	err     error
}

func (launcher *nativeLauncher) Start(ctx context.Context, activation managedherder.Activation) (runtimeInstance, error) {
	if err := validateSlotFilesystem(launcher.config); err != nil {
		return nil, err
	}
	readinessToken, err := newReadinessToken()
	if err != nil {
		return nil, err
	}
	executable, err := launcher.executor.LookPath(launcher.config.Native.Executable)
	if err != nil {
		return nil, fmt.Errorf("resolve native managed runtime executable: %w", err)
	}
	if !filepath.IsAbs(executable) || filepath.Clean(executable) != executable {
		return nil, fmt.Errorf("resolved native managed runtime executable must be an absolute normalized path")
	}
	if executable != launcher.config.Native.Executable {
		return nil, fmt.Errorf("resolved native managed runtime executable does not match local owner policy")
	}
	if err := validateTrustedExecutable(executable); err != nil {
		return nil, err
	}
	if err := validateTrustedProviderExecutable(launcher.config.Native.ProviderExecutable); err != nil {
		return nil, err
	}
	command := runner.Command{
		Path:        executable,
		Arguments:   slices.Clone(launcher.config.Native.Arguments),
		Directory:   launcher.config.Workspace,
		Environment: nativeEnvironment(launcher.config, activation, readinessToken),
	}
	process, err := launcher.executor.Start(ctx, command)
	if err != nil {
		return nil, fmt.Errorf("start native managed runtime: %w", err)
	}
	if process == nil {
		return nil, fmt.Errorf("start native managed runtime: executor returned no process")
	}
	instance := &nativeInstance{
		process: process, stopTimeout: launcher.config.Native.StopTimeout,
		completion: make(chan struct{}), probe: launcher.probe,
		expectation: ReadinessExpectation{Endpoint: launcher.config.Native.ReadinessURL, Token: readinessToken},
		route: runtimeRoute{
			slotID: launcher.config.SlotID, generation: launcher.config.Generation,
			activation: activation.Digest(), endpoint: launcher.config.Native.ReadinessURL, token: readinessToken,
		},
	}
	go instance.observeExit()
	readyCtx, cancel := readinessContext(ctx)
	defer cancel()
	probeDone := make(chan error, 1)
	go func() {
		probeDone <- launcher.probe.Wait(readyCtx, instance.expectation)
	}()

	select {
	case err := <-probeDone:
		if err == nil {
			select {
			case <-process.Done():
				return failedNativeStart(instance, fmt.Errorf("native managed runtime exited before readiness was committed"))
			default:
				return instance, nil
			}
		}
		return failedNativeStart(instance, fmt.Errorf("native managed runtime readiness failed: %w", err))
	case <-process.Done():
		cancel()
		return failedNativeStart(instance, fmt.Errorf("native managed runtime exited before readiness"))
	case <-readyCtx.Done():
		cancel()
		return failedNativeStart(instance, fmt.Errorf("native managed runtime readiness failed: %w", readyCtx.Err()))
	}
}

func nativeEnvironment(config Config, activation managedherder.Activation, readinessToken string) []string {
	environment := make([]string, 0, len(nativeEnvironmentAllowlist)+12)
	for _, name := range nativeEnvironmentAllowlist {
		if value, ok := os.LookupEnv(name); ok {
			environment = append(environment, name+"="+value)
		}
	}
	environment = append(environment,
		"HOME="+filepath.Join(config.SlotDirectory, "home"),
		"DISABLE_AUTOUPDATER=1",
		"KAGENT_CONFIG_JSON="+string(activation.ConfigJSON),
		"KAGENT_AGENT_CARD_JSON="+string(activation.AgentCardJSON),
		"YOUROWN_CHAT_MANAGED_SLOT_ID="+config.SlotID,
		"YOUROWN_CHAT_MANAGED_GENERATION="+strconv.FormatUint(config.Generation, 10),
		"YOUROWN_CHAT_MANAGED_ACTIVATION="+activation.Digest(),
		"YOUROWN_CHAT_READINESS_TOKEN="+readinessToken,
	)
	if config.Runtime == materialize.ProviderCodex {
		environment = append(environment,
			"CODEX_HOME="+config.Native.ProviderHome,
			"CODEX_BIN="+config.Native.ProviderExecutable,
		)
	} else {
		environment = append(environment,
			"CLAUDE_CONFIG_DIR="+config.Native.ProviderHome,
			"CLAUDE_BIN="+config.Native.ProviderExecutable,
		)
	}
	return environment
}

func (instance *nativeInstance) Stop(ctx context.Context) error {
	instance.mu.Lock()
	defer instance.mu.Unlock()
	if instance.stopped {
		return instance.err
	}
	instance.err = stopNativeProcess(ctx, instance.process, instance.stopTimeout)
	if instance.err == nil {
		instance.stopped = true
	}
	return instance.err
}

func (instance *nativeInstance) Completion() <-chan struct{} { return instance.completion }

func (instance *nativeInstance) Route() runtimeRoute { return instance.route }

func (instance *nativeInstance) Check(ctx context.Context) error {
	select {
	case <-instance.process.Done():
		return fmt.Errorf("native managed runtime is no longer running")
	default:
	}
	readyCtx, cancel := readinessContext(ctx)
	defer cancel()
	if err := instance.probe.Wait(readyCtx, instance.expectation); err != nil {
		return fmt.Errorf("native managed runtime readiness recheck failed: %w", err)
	}
	select {
	case <-instance.process.Done():
		return fmt.Errorf("native managed runtime exited during readiness recheck")
	default:
		return nil
	}
}

func (instance *nativeInstance) observeExit() {
	<-instance.process.Done()
	ctx, cancel := context.WithTimeout(context.Background(), instance.stopTimeout)
	_ = instance.Stop(ctx)
	cancel()
	instance.complete.Do(func() { close(instance.completion) })
}

func stopNativeProcess(parent context.Context, process runner.Process, timeout time.Duration) error {
	if process == nil {
		return nil
	}
	if err := process.Terminate(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("terminate native managed runtime process group: %w", err)
	}
	ctx, cancel := stopContext(parent, timeout)
	defer cancel()
	select {
	case <-process.Done():
		// The direct child may have daemonized descendants in its process group.
		// A final group kill is required even after the leader has exited.
		if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("kill remaining native managed runtime process group: %w", err)
		}
		return nil
	case <-ctx.Done():
		if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("kill native managed runtime process group: %w", err)
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		select {
		case <-process.Done():
			return nil
		case <-cleanupCtx.Done():
			return fmt.Errorf("native managed runtime process group did not exit after kill")
		}
	}
}

func failedNativeStart(instance *nativeInstance, cause error) (runtimeInstance, error) {
	ctx, cancel := context.WithTimeout(context.Background(), instance.stopTimeout)
	defer cancel()
	if cleanupErr := instance.Stop(ctx); cleanupErr != nil {
		return instance, fmt.Errorf("%w; cleanup is uncertain: %v", cause, cleanupErr)
	}
	return nil, cause
}

var _ launcher = (*nativeLauncher)(nil)
var _ runtimeInstance = (*nativeInstance)(nil)
var _ completionRuntime = (*nativeInstance)(nil)
var _ healthRuntime = (*nativeInstance)(nil)
var _ routedRuntime = (*nativeInstance)(nil)
