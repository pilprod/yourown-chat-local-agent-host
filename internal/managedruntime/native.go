package managedruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedherder"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/manageduserhome"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/substrateclient"
)

var nativeEnvironmentAllowlist = []string{
	"PATH", "TMPDIR", "TMP", "TEMP", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
}

const maximumTokenSeparationAttempts = 8

type nativeLaunchTokens struct {
	readiness string
	transport string
}

type runtimeTokenGenerator func() (string, error)

type nativeLauncher struct {
	config      Config
	executor    runner.Executor
	probe       ReadinessProbe
	actorEgress substrateclient.ActorEgressDialer
}

type nativeInstance struct {
	process     runner.Process
	stopTimeout time.Duration
	completion  chan struct{}
	complete    sync.Once
	probe       ReadinessProbe
	expectation ReadinessExpectation
	route       runtimeRoute
	egressProxy *nativeActorEgressProxy

	mu      sync.Mutex
	stopped bool
	err     error
}

func (launcher *nativeLauncher) Start(ctx context.Context, activation managedherder.Activation) (runtimeInstance, error) {
	if managedruntimecontract.IsKagentExternal(launcher.config.RuntimeContract) {
		if err := validateKagentExternalPlatform(runtime.GOOS); err != nil {
			return nil, err
		}
	}
	if err := validateSlotFilesystem(launcher.config); err != nil {
		return nil, err
	}
	tokens, err := newNativeLaunchTokens(launcher.config.RuntimeContract)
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
	arguments, err := nativeArguments(launcher.config, activation)
	if err != nil {
		return nil, err
	}
	var egressProxy *nativeActorEgressProxy
	if launcher.actorEgress != nil && managedruntimecontract.IsKagentExternal(launcher.config.RuntimeContract) {
		egressProxy, err = startNativeActorEgressProxy(ctx, launcher.config.SlotID, substrateclient.ActorEgressIdentity{
			Atespace: activation.Atespace,
			Name:     activation.ActorName,
			UID:      activation.ActorUID,
		}, launcher.actorEgress)
		if err != nil {
			return nil, err
		}
	}
	closeProxy := func() {
		if egressProxy != nil {
			cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = egressProxy.Close(cleanupContext)
			cancel()
		}
	}
	proxyURL := ""
	if egressProxy != nil {
		proxyURL = egressProxy.URL()
	}
	environment, err := nativeEnvironmentWithActorEgress(launcher.config, activation, tokens, proxyURL)
	if err != nil {
		closeProxy()
		return nil, err
	}
	command := runner.Command{
		Path:        executable,
		Arguments:   arguments,
		Directory:   launcher.config.Workspace,
		Environment: environment,
	}
	process, err := launcher.executor.Start(ctx, command)
	if err != nil {
		closeProxy()
		return nil, fmt.Errorf("start native managed runtime: %w", err)
	}
	if process == nil {
		closeProxy()
		return nil, fmt.Errorf("start native managed runtime: executor returned no process")
	}
	instance := &nativeInstance{
		process: process, stopTimeout: launcher.config.Native.StopTimeout,
		completion: make(chan struct{}), probe: launcher.probe,
		expectation: ReadinessExpectation{
			Endpoint:          launcher.config.Native.ReadinessURL,
			ReadinessToken:    tokens.readiness,
			TransportToken:    tokens.transport,
			TransportProtocol: transportProtocol(launcher.config.RuntimeContract),
		},
		egressProxy: egressProxy,
		route: runtimeRoute{
			slotID: launcher.config.SlotID, generation: launcher.config.Generation,
			activation: activation.Digest(), endpoint: launcher.config.Native.ReadinessURL,
			transportToken: tokens.transport, protocol: transportProtocol(launcher.config.RuntimeContract),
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

func validateKagentExternalPlatform(goos string) error {
	switch goos {
	case "darwin", "linux":
		return nil
	default:
		return ErrKagentExternalPlatform
	}
}

func validateKagentCodexPlatform(goos string) error { return validateKagentExternalPlatform(goos) }

func newNativeLaunchTokens(contract managedruntimecontract.Contract) (nativeLaunchTokens, error) {
	return newNativeLaunchTokensWithGenerators(contract, newReadinessToken, newTransportToken)
}

func newNativeLaunchTokensWithGenerators(
	contract managedruntimecontract.Contract,
	readinessGenerator runtimeTokenGenerator,
	transportGenerator runtimeTokenGenerator,
) (nativeLaunchTokens, error) {
	normalized, err := managedruntimecontract.Normalize(contract)
	if err != nil {
		return nativeLaunchTokens{}, err
	}
	if readinessGenerator == nil || transportGenerator == nil {
		return nativeLaunchTokens{}, fmt.Errorf("managed runtime token generator is unavailable")
	}
	readiness, err := readinessGenerator()
	if err != nil {
		return nativeLaunchTokens{}, err
	}
	if !readinessTokenPattern.MatchString(readiness) {
		return nativeLaunchTokens{}, fmt.Errorf("generated managed runtime readiness token is invalid")
	}
	if normalized == managedruntimecontract.ClientLocalV2 {
		return nativeLaunchTokens{readiness: readiness, transport: readiness}, nil
	}
	for range maximumTokenSeparationAttempts {
		transport, err := transportGenerator()
		if err != nil {
			return nativeLaunchTokens{}, err
		}
		if !readinessTokenPattern.MatchString(transport) {
			return nativeLaunchTokens{}, fmt.Errorf("generated managed runtime transport token is invalid")
		}
		if transport != readiness {
			return nativeLaunchTokens{readiness: readiness, transport: transport}, nil
		}
	}
	return nativeLaunchTokens{}, fmt.Errorf("generate independent managed runtime transport token")
}

func (tokens nativeLaunchTokens) validate(contract managedruntimecontract.Contract) error {
	normalized, err := managedruntimecontract.Normalize(contract)
	if err != nil {
		return err
	}
	if !readinessTokenPattern.MatchString(tokens.readiness) {
		return fmt.Errorf("native managed runtime readiness token is invalid")
	}
	if !readinessTokenPattern.MatchString(tokens.transport) {
		return fmt.Errorf("native managed runtime transport token is invalid")
	}
	switch normalized {
	case managedruntimecontract.ClientLocalV2:
		if tokens.readiness != tokens.transport {
			return fmt.Errorf("legacy native managed runtime requires its single launch token")
		}
	case managedruntimecontract.KagentCodexV1, managedruntimecontract.KagentClaudeV1:
		if tokens.readiness == tokens.transport {
			return fmt.Errorf("kagent external readiness and transport tokens must be independent")
		}
	}
	return nil
}

func nativeEnvironment(config Config, activation managedherder.Activation, tokens nativeLaunchTokens) ([]string, error) {
	return nativeEnvironmentWithActorEgress(config, activation, tokens, "")
}

func nativeEnvironmentWithActorEgress(config Config, activation managedherder.Activation, tokens nativeLaunchTokens, proxyURL string) ([]string, error) {
	return nativeEnvironmentForPlatform(config, activation, tokens, proxyURL, runtime.GOOS, manageduserhome.Current)
}

func nativeEnvironmentForPlatform(
	config Config,
	activation managedherder.Activation,
	tokens nativeLaunchTokens,
	proxyURL string,
	goos string,
	currentUserHome func() (string, error),
) ([]string, error) {
	if err := tokens.validate(config.RuntimeContract); err != nil {
		return nil, err
	}
	environment := make([]string, 0, len(nativeEnvironmentAllowlist)+12)
	for _, name := range nativeEnvironmentAllowlist {
		if proxyURL != "" && isProxyEnvironmentName(name) {
			continue
		}
		if value, ok := os.LookupEnv(name); ok {
			environment = append(environment, name+"="+value)
		}
	}
	home := filepath.Join(config.SlotDirectory, "home")
	if goos == "darwin" && config.Runtime == materialize.ProviderClaude && config.RuntimeContract == managedruntimecontract.KagentClaudeV1 {
		if currentUserHome == nil {
			return nil, fmt.Errorf("resolve current OS user home for managed Claude Keychain: resolver is unavailable")
		}
		var err error
		home, err = currentUserHome()
		if err != nil {
			return nil, fmt.Errorf("resolve current OS user home for managed Claude Keychain: %w", err)
		}
	}
	environment = append(environment,
		"HOME="+home,
		"DISABLE_AUTOUPDATER=1",
		"KAGENT_CONFIG_JSON="+string(activation.ConfigJSON),
		"KAGENT_AGENT_CARD_JSON="+string(activation.AgentCardJSON),
		"YOUROWN_CHAT_MANAGED_SLOT_ID="+config.SlotID,
		"YOUROWN_CHAT_MANAGED_GENERATION="+strconv.FormatUint(config.Generation, 10),
		"YOUROWN_CHAT_MANAGED_ACTIVATION="+activation.Digest(),
		readinessEnvName+"="+tokens.readiness,
	)
	if managedruntimecontract.IsKagentExternal(config.RuntimeContract) {
		environment = append(environment, transportEnvName+"="+tokens.transport)
		if proxyURL != "" {
			environment = append(environment,
				"HTTP_PROXY="+proxyURL,
				"HTTPS_PROXY="+proxyURL,
				"ALL_PROXY="+proxyURL,
				"http_proxy="+proxyURL,
				"https_proxy="+proxyURL,
				"all_proxy="+proxyURL,
				"NO_PROXY=127.0.0.1,localhost",
				"no_proxy=127.0.0.1,localhost",
			)
		}
		return environment, nil
	}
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
	return environment, nil
}

func isProxyEnvironmentName(name string) bool {
	switch name {
	case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy":
		return true
	default:
		return false
	}
}

func (instance *nativeInstance) Stop(ctx context.Context) error {
	instance.mu.Lock()
	defer instance.mu.Unlock()
	if instance.stopped {
		return instance.err
	}
	processErr := stopNativeProcess(ctx, instance.process, instance.stopTimeout)
	var proxyErr error
	if instance.egressProxy != nil {
		proxyErr = instance.egressProxy.Close(ctx)
	}
	instance.err = errors.Join(processErr, proxyErr)
	if instance.err == nil {
		instance.stopped = true
	}
	return instance.err
}

func (instance *nativeInstance) Completion() <-chan struct{} { return instance.completion }

func (instance *nativeInstance) CleanupError() error {
	instance.mu.Lock()
	defer instance.mu.Unlock()
	return instance.err
}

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
		// A failed graceful signal is not itself lifecycle uncertainty. The
		// stronger kill may still produce a fully proven, safely reusable slot.
		killErr := process.Kill()
		waitErr := waitForNativeProcessGroupExit(process)
		if waitErr == nil {
			return nil
		}
		return errors.Join(
			fmt.Errorf("terminate native managed runtime process group: %w", err),
			nativeCleanupError("kill native managed runtime process group after terminate failure", killErr),
			waitErr,
		)
	}
	ctx, cancel := stopContext(parent, timeout)
	defer cancel()
	select {
	case <-process.Done():
		// The direct child may have daemonized descendants in its process group.
		// A final group kill is required even after the leader has exited.
		killErr := process.Kill()
		waitErr := waitForNativeProcessGroupExit(process)
		if waitErr != nil {
			return errors.Join(nativeCleanupError("kill remaining native managed runtime process group", killErr), waitErr)
		}
		return nil
	case <-ctx.Done():
		killErr := process.Kill()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		select {
		case <-process.Done():
			waitErr := waitForNativeProcessGroupExit(process)
			if waitErr != nil {
				return errors.Join(nativeCleanupError("kill native managed runtime process group", killErr), waitErr)
			}
			return nil
		case <-cleanupCtx.Done():
			return errors.Join(
				ErrNativeProcessGroupUncertain,
				nativeCleanupError("kill native managed runtime process group", killErr),
				fmt.Errorf("native managed runtime direct child did not exit after process-group kill"),
			)
		}
	}
}

func waitForNativeProcessGroupExit(process runner.Process) error {
	waiter, ok := process.(runner.ProcessGroupWaiter)
	if !ok {
		return errors.Join(ErrNativeProcessGroupUncertain, fmt.Errorf("runner cannot prove native managed runtime process-group exit"))
	}
	if err := waiter.WaitForProcessGroupExit(5 * time.Second); err != nil {
		return errors.Join(ErrNativeProcessGroupUncertain, fmt.Errorf("prove native managed runtime process-group exit: %w", err))
	}
	return nil
}

func nativeCleanupError(operation string, err error) error {
	if err == nil || errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func failedNativeStart(instance *nativeInstance, cause error) (runtimeInstance, error) {
	ctx, cancel := context.WithTimeout(context.Background(), instance.stopTimeout)
	defer cancel()
	if cleanupErr := instance.Stop(ctx); cleanupErr != nil {
		return instance, errors.Join(cause, fmt.Errorf("native managed runtime cleanup is uncertain: %w", cleanupErr))
	}
	return nil, cause
}

var _ launcher = (*nativeLauncher)(nil)
var _ runtimeInstance = (*nativeInstance)(nil)
var _ completionRuntime = (*nativeInstance)(nil)
var _ cleanupStatusRuntime = (*nativeInstance)(nil)
var _ healthRuntime = (*nativeInstance)(nil)
var _ routedRuntime = (*nativeInstance)(nil)
