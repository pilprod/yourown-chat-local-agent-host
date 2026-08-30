// Package managedruntime owns the process/container lifecycle for one enrolled
// ExternalSlot. It is deliberately separate from the BYD runner surface: the
// cluster supplies only a validated activation, while launcher choice, paths,
// executable selection, and network policy remain local-owner decisions.
package managedruntime

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedconfig"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedherder"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedslotlock"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedtransport"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/substrateclient"
)

const (
	activationConfigVersion = "v2"
	readinessPath           = "/readyz"
	readinessEnvName        = "YOUROWN_CHAT_READINESS_TOKEN"
	transportEnvName        = "YOUROWN_CHAT_TRANSPORT_TOKEN"
	readinessTimeout        = 30 * time.Second
	defaultStopTimeout      = 30 * time.Second
	maximumStopTimeout      = 5 * time.Minute
	actorRuntimeDialTimeout = 5 * time.Second
)

var (
	slotIDPattern                  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	pinnedImagePattern             = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)
	modelEffortPattern             = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	objectNamePattern              = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9.]{0,251}[a-z0-9])?$`)
	readinessTokenPattern          = regexp.MustCompile(`^[0-9a-f]{64}$`)
	ErrSlotBusy                    = managedslotlock.ErrBusy
	ErrActivation                  = errors.New("managed runtime activation does not match the active slot")
	ErrLifecycleUnknown            = managedherder.ErrRuntimeLifecycleUnknown
	ErrControllerDraining          = errors.New("managed runtime controller is permanently draining")
	ErrUnsupportedInput            = errors.New("managed runtime declarative input is not materialized locally")
	ErrActorRuntimeUnavailable     = errors.New("managed Actor runtime is unavailable")
	ErrKagentExternalPlatform      = errors.New("native kagent external-host mode requires Linux or macOS")
	ErrNativeProcessGroupUncertain = errors.New("native managed runtime process-group cleanup is uncertain")
	// ErrKagentCodexPlatform is retained for compatibility with callers that
	// predate the shared Codex/Claude external-host platform gate.
	ErrKagentCodexPlatform = ErrKagentExternalPlatform
)

// Config is one local-owner slot policy. It contains no cluster desired state
// and is not loaded by the BYD command surface.
type Config struct {
	SlotID string
	// Generation is the nonzero Broker Ready session_generation that owns the
	// slot. It is never a client-local launch counter.
	Generation      uint64
	Runtime         materialize.Provider
	RuntimeContract managedruntimecontract.Contract
	Launcher        runner.Mode
	SlotDirectory   string
	Workspace       string
	Native          NativeConfig
	Docker          DockerConfig
}

// NativeConfig maps one digest-pinned image identity to a locally approved
// runtime executable. Legacy arguments and the readiness endpoint are local
// owner policy; the kagent Codex contract constructs its arguments internally.
// WorkloadSpec cannot supply either form.
type NativeConfig struct {
	Image              string
	Executable         string
	ProviderExecutable string
	ProviderHome       string
	Arguments          []string
	ReadinessURL       string
	StopTimeout        time.Duration
	// HostFilesystemAccess is an explicit local-owner opt-in required before a
	// cluster-selected skill can run in a native process with host-readable tools.
	HostFilesystemAccess string
}

// DockerConfig maps exactly one digest-pinned owner-approved image and permits
// only Docker's bridge network in this slice. Host, container, and arbitrary
// named networks require an explicit future policy contract and therefore fail
// validation.
type DockerConfig struct {
	Executable  string
	Image       string
	Network     string
	StopTimeout time.Duration
}

// ReadinessExpectation binds a readiness response to the exact process or
// container started for this activation. ReadinessToken authenticates the
// /readyz response while TransportToken keys the selected connection
// authentication protocol. Both are local lifecycle state and must never be
// logged or serialized into cluster desired state.
type ReadinessExpectation struct {
	Endpoint          string
	ReadinessToken    string
	TransportToken    string
	TransportProtocol managedtransport.Protocol
}

// Format prevents either nonce from entering generic logs.
func (ReadinessExpectation) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed runtime readiness expectation [tokens redacted]")
}

// ReadinessProbe waits until the fixed local /readyz endpoint proves knowledge
// of the per-launch nonce. Implementations must honor context cancellation.
type ReadinessProbe interface {
	Wait(context.Context, ReadinessExpectation) error
}

type runtimeInstance interface {
	Stop(context.Context) error
}

type runtimeRoute struct {
	slotID         string
	generation     uint64
	activation     string
	endpoint       string
	transportToken string
	protocol       managedtransport.Protocol
}

type routedRuntime interface {
	Route() runtimeRoute
}

type completionRuntime interface {
	Completion() <-chan struct{}
}

type healthRuntime interface {
	Check(context.Context) error
}

type cleanupStatusRuntime interface {
	CleanupError() error
}

type launcher interface {
	Start(context.Context, managedherder.Activation) (runtimeInstance, error)
}

type recoveryLauncher interface {
	RecoverStop(context.Context, managedherder.Activation) error
}

type operationKind uint8

const (
	operationStart operationKind = iota + 1
	operationStop
)

type operation struct {
	kind operationKind
	key  string
	done chan struct{}
	err  error
}

type activeRuntime struct {
	key      string
	instance runtimeInstance
	stopErr  error
}

// SlotController implements managedherder.RuntimeController for exactly one
// slot and one provider-session generation. Concurrent exact calls join the
// in-flight operation; a different activation never affects the active one.
type SlotController struct {
	config   Config
	launcher launcher

	mu          sync.Mutex
	operation   *operation
	active      *activeRuntime
	draining    bool
	slotLock    *slotLifecycleLock
	dialContext func(context.Context, string, string) (net.Conn, error)
}

// NewSlotController validates local owner policy and constructs the selected
// launcher and acquires the owner-only cross-process slot lease. It performs no
// process or Docker lifecycle operation.
func NewSlotController(config Config, executor runner.Executor, probe ReadinessProbe) (*SlotController, error) {
	return newSlotController(config, executor, probe, nil, false)
}

// NewSlotControllerWithActorEgress constructs the production ExternalSlot
// controller. Kagent external native runtimes require the session-scoped
// dialer; legacy and Docker launchers keep their existing network behavior.
func NewSlotControllerWithActorEgress(
	config Config,
	executor runner.Executor,
	probe ReadinessProbe,
	egress substrateclient.ActorEgressDialer,
) (*SlotController, error) {
	return newSlotController(config, executor, probe, egress, true)
}

func newSlotController(
	config Config,
	executor runner.Executor,
	probe ReadinessProbe,
	egress substrateclient.ActorEgressDialer,
	requireManagedEgress bool,
) (*SlotController, error) {
	canonical, err := canonicalConfig(config)
	if err != nil {
		return nil, err
	}
	if executor == nil {
		return nil, fmt.Errorf("managed runtime executor is required")
	}
	if probe == nil {
		return nil, fmt.Errorf("managed runtime readiness probe is required")
	}

	var selected launcher
	switch canonical.Launcher {
	case runner.ModeNative:
		if requireManagedEgress && managedruntimecontract.IsKagentExternal(canonical.RuntimeContract) && egress == nil {
			return nil, fmt.Errorf("managed native Actor egress dialer is required")
		}
		selected = &nativeLauncher{config: canonical, executor: executor, probe: probe, actorEgress: egress}
	case runner.ModeDocker:
		selected = &dockerLauncher{config: canonical, executor: executor, probe: probe}
	default:
		return nil, fmt.Errorf("managed runtime launcher is unsupported")
	}
	lock, err := acquireSlotLifecycleLock(canonical)
	if err != nil {
		return nil, err
	}
	return &SlotController{
		config: canonical, launcher: selected, slotLock: lock,
		dialContext: (&net.Dialer{Timeout: actorRuntimeDialTimeout}).DialContext,
	}, nil
}

// DialActorRuntime opens one activation-scoped connection to the exact active
// runtime. It never retries or follows a replacement activation. Transport
// authentication completes before any A2A bytes and the raw TCP connection is
// returned so the ingress proxy retains CloseWrite half-close semantics. Kagent
// Codex uses protocol v2 and requires server proof before this method returns;
// legacy runtimes retain the one-way v1 preamble.
func (controller *SlotController) DialActorRuntime(ctx context.Context, slotID string) (net.Conn, error) {
	if controller == nil || ctx == nil || slotID != controller.config.SlotID {
		return nil, ErrActorRuntimeUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	controller.mu.Lock()
	if controller.draining || controller.slotLock == nil || controller.operation != nil || controller.active == nil || controller.active.stopErr != nil {
		controller.mu.Unlock()
		return nil, ErrActorRuntimeUnavailable
	}
	active := controller.active
	routed, ok := active.instance.(routedRuntime)
	if !ok {
		controller.mu.Unlock()
		return nil, ErrActorRuntimeUnavailable
	}
	route := routed.Route()
	if !validRuntimeRoute(controller.config, active.key, route) {
		controller.mu.Unlock()
		return nil, ErrActorRuntimeUnavailable
	}
	address, err := runtimeRouteAddress(route.endpoint)
	if err != nil {
		controller.mu.Unlock()
		return nil, ErrActorRuntimeUnavailable
	}
	dial := controller.dialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: actorRuntimeDialTimeout}).DialContext
	}
	controller.mu.Unlock()

	connection, err := dial(ctx, "tcp", address)
	if err != nil || connection == nil {
		if connection != nil {
			_ = connection.Close()
		}
		if contextErr := ctx.Err(); contextErr != nil {
			return nil, contextErr
		}
		return nil, ErrActorRuntimeUnavailable
	}
	if _, ok := connection.(interface{ CloseWrite() error }); !ok {
		_ = connection.Close()
		return nil, ErrActorRuntimeUnavailable
	}
	if err := managedtransport.AuthenticateClient(ctx, connection, route.transportToken, route.protocol); err != nil {
		_ = connection.Close()
		if contextErr := ctx.Err(); contextErr != nil {
			return nil, contextErr
		}
		return nil, ErrActorRuntimeUnavailable
	}

	controller.mu.Lock()
	postRoute := routed.Route()
	valid := !controller.draining && controller.slotLock != nil && controller.operation == nil && controller.active == active &&
		active.stopErr == nil && validRuntimeRoute(controller.config, active.key, postRoute) && postRoute == route
	controller.mu.Unlock()
	if !valid {
		_ = connection.Close()
		return nil, ErrActorRuntimeUnavailable
	}
	return connection, nil
}

func validRuntimeRoute(config Config, activeKey string, route runtimeRoute) bool {
	return route.slotID == config.SlotID && route.generation == config.Generation && route.activation == activeKey &&
		readinessTokenPattern.MatchString(route.transportToken) && route.protocol == transportProtocol(config.RuntimeContract) &&
		validateReadinessURL(route.endpoint) == nil
}

func transportProtocol(contract managedruntimecontract.Contract) managedtransport.Protocol {
	if managedruntimecontract.IsKagentExternal(contract) {
		return managedtransport.ProtocolV2
	}
	return managedtransport.ProtocolV1
}

func runtimeRouteAddress(endpoint string) (string, error) {
	if err := validateReadinessURL(endpoint); err != nil {
		return "", err
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	return parsed.Host, nil
}

// Start launches one exact activation. An exact retry joins or reuses the
// existing runtime; a different Actor or spec fails closed.
func (controller *SlotController) Start(ctx context.Context, activation managedherder.Activation) error {
	if controller == nil || controller.launcher == nil {
		return fmt.Errorf("managed runtime controller is unavailable")
	}
	key, err := validateActivation(controller.config, activation)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	for {
		controller.mu.Lock()
		if controller.draining {
			controller.mu.Unlock()
			return ErrControllerDraining
		}
		if controller.slotLock == nil {
			controller.mu.Unlock()
			return fmt.Errorf("%w: local slot ownership is unavailable", ErrLifecycleUnknown)
		}
		if current := controller.operation; current != nil {
			if current.key != key {
				controller.mu.Unlock()
				return ErrSlotBusy
			}
			done := current.done
			kind := current.kind
			controller.mu.Unlock()
			if err := waitOperation(ctx, done); err != nil {
				return err
			}
			if kind == operationStart {
				return current.err
			}
			continue
		}
		if controller.active != nil {
			if controller.active.key == key {
				if controller.active.stopErr == nil {
					checker, ok := controller.active.instance.(healthRuntime)
					if !ok {
						controller.mu.Unlock()
						return nil
					}
					active := controller.active
					current := &operation{kind: operationStart, key: key, done: make(chan struct{})}
					controller.operation = current
					controller.mu.Unlock()

					checkErr := checker.Check(ctx)
					controller.mu.Lock()
					if checkErr != nil && ctx.Err() == nil && controller.active == active {
						controller.active.stopErr = checkErr
					}
					current.err = checkErr
					controller.operation = nil
					close(current.done)
					controller.mu.Unlock()
					return checkErr
				}
				instance := controller.active.instance
				current := &operation{kind: operationStop, key: key, done: make(chan struct{})}
				controller.operation = current
				controller.mu.Unlock()

				cleanupErr := controller.quarantineUncertainNativeCleanup(instance.Stop(ctx))
				controller.mu.Lock()
				if cleanupErr == nil {
					controller.active = nil
				} else {
					controller.active.stopErr = cleanupErr
				}
				current.err = cleanupErr
				controller.operation = nil
				close(current.done)
				controller.mu.Unlock()
				if cleanupErr != nil {
					return ErrLifecycleUnknown
				}
				continue
			}
			controller.mu.Unlock()
			return ErrSlotBusy
		}
		current := &operation{kind: operationStart, key: key, done: make(chan struct{})}
		controller.operation = current
		controller.mu.Unlock()

		instance, launchErr := controller.launcher.Start(ctx, activation)
		if launchErr == nil && instance == nil {
			launchErr = fmt.Errorf("managed runtime launcher returned no instance")
		}
		if launchErr != nil && instance != nil {
			launchErr = errors.Join(launchErr, ErrLifecycleUnknown)
		}
		launchErr = controller.quarantineUncertainNativeCleanup(launchErr)
		controller.mu.Lock()
		var completion <-chan struct{}
		if launchErr == nil {
			controller.active = &activeRuntime{key: key, instance: instance}
			if observed, ok := instance.(completionRuntime); ok {
				completion = observed.Completion()
			}
		} else if instance != nil {
			controller.active = &activeRuntime{key: key, instance: instance, stopErr: launchErr}
		}
		current.err = launchErr
		controller.operation = nil
		close(current.done)
		controller.mu.Unlock()
		if completion != nil {
			go controller.observeCompletion(key, instance, completion)
		}
		return launchErr
	}
}

func (controller *SlotController) observeCompletion(key string, instance runtimeInstance, completion <-chan struct{}) {
	<-completion
	completionErr := error(ErrLifecycleUnknown)
	if status, ok := instance.(cleanupStatusRuntime); ok {
		completionErr = errors.Join(completionErr, controller.quarantineUncertainNativeCleanup(status.CleanupError()))
	}
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if controller.operation == nil && controller.active != nil && controller.active.key == key && controller.active.instance == instance {
		controller.active.stopErr = completionErr
	}
}

// quarantineUncertainNativeCleanup converts an unprovable native process-group
// stop into persistent fail-closed slot state. It may run after an unexpected
// process exit as well as an explicit Stop/Drain, so it intentionally owns its
// synchronization instead of relying on a particular controller operation.
func (controller *SlotController) quarantineUncertainNativeCleanup(cleanupErr error) error {
	if cleanupErr == nil || !errors.Is(cleanupErr, ErrNativeProcessGroupUncertain) {
		return cleanupErr
	}
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if controller.slotLock == nil {
		return errors.Join(cleanupErr, fmt.Errorf("%w: local slot ownership is unavailable for quarantine", ErrLifecycleUnknown))
	}
	if err := controller.slotLock.Quarantine(); err != nil {
		return errors.Join(cleanupErr, fmt.Errorf("%w: persist native process-group quarantine: %v", ErrLifecycleUnknown, err))
	}
	return errors.Join(cleanupErr, ErrLifecycleUnknown)
}

// Stop terminates only the exact active activation. A completed Stop is
// idempotent, including after a client reconnect.
func (controller *SlotController) Stop(ctx context.Context, activation managedherder.Activation) error {
	if controller == nil || controller.launcher == nil {
		return fmt.Errorf("managed runtime controller is unavailable")
	}
	key, err := validateActivation(controller.config, activation)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	for {
		controller.mu.Lock()
		if current := controller.operation; current != nil {
			if current.key != key {
				controller.mu.Unlock()
				return ErrActivation
			}
			done := current.done
			kind := current.kind
			controller.mu.Unlock()
			if err := waitOperation(ctx, done); err != nil {
				return err
			}
			if kind == operationStop {
				return current.err
			}
			if current.err != nil {
				continue
			}
			continue
		}
		if controller.active == nil {
			controller.mu.Unlock()
			return nil
		}
		if controller.active.key != key {
			controller.mu.Unlock()
			return ErrActivation
		}
		instance := controller.active.instance
		current := &operation{kind: operationStop, key: key, done: make(chan struct{})}
		controller.operation = current
		controller.mu.Unlock()

		stopErr := controller.quarantineUncertainNativeCleanup(instance.Stop(ctx))
		controller.mu.Lock()
		if stopErr == nil {
			controller.active = nil
		} else {
			controller.active.stopErr = stopErr
		}
		current.err = stopErr
		controller.operation = nil
		close(current.done)
		controller.mu.Unlock()
		return stopErr
	}
}

// RecoverStop handles Terminate as the first lifecycle call after a client
// restart. It never infers absence from an empty in-memory controller: Docker
// recovers exact owner state from its durable lease, while launchers without a
// durable recovery identity fail closed.
func (controller *SlotController) RecoverStop(ctx context.Context, activation managedherder.Activation) error {
	if controller == nil || controller.launcher == nil {
		return fmt.Errorf("managed runtime controller is unavailable")
	}
	if _, err := validateActivation(controller.config, activation); err != nil {
		return err
	}
	terminationKey, err := validateTerminationDigest(activation)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key := "terminate:" + terminationKey

	for {
		controller.mu.Lock()
		if controller.draining {
			controller.mu.Unlock()
			return ErrControllerDraining
		}
		if controller.slotLock == nil {
			controller.mu.Unlock()
			return fmt.Errorf("%w: local slot ownership is unavailable", ErrLifecycleUnknown)
		}
		if current := controller.operation; current != nil {
			if current.key != key || current.kind != operationStop {
				controller.mu.Unlock()
				return ErrSlotBusy
			}
			done := current.done
			controller.mu.Unlock()
			if err := waitOperation(ctx, done); err != nil {
				return err
			}
			return current.err
		}
		if controller.active != nil {
			controller.mu.Unlock()
			return ErrSlotBusy
		}
		current := &operation{kind: operationStop, key: key, done: make(chan struct{})}
		controller.operation = current
		controller.mu.Unlock()

		recoverer, ok := controller.launcher.(recoveryLauncher)
		recoverErr := error(ErrLifecycleUnknown)
		if ok {
			recoverErr = recoverer.RecoverStop(ctx, activation)
		}
		recoverErr = controller.quarantineUncertainNativeCleanup(recoverErr)
		controller.mu.Lock()
		current.err = recoverErr
		controller.operation = nil
		close(current.done)
		controller.mu.Unlock()
		return recoverErr
	}
}

// Drain terminates whichever exact activation this session-scoped controller
// owns. The Broker-session adapter must call Drain before discarding the
// controller or advancing to another Ready session_generation. It is not an
// Actor-facing operation and performs no identity relaxation on Stop.
func (controller *SlotController) Drain(ctx context.Context) error {
	if controller == nil || controller.launcher == nil {
		return fmt.Errorf("managed runtime controller is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for {
		controller.mu.Lock()
		controller.draining = true
		if current := controller.operation; current != nil {
			done := current.done
			controller.mu.Unlock()
			if err := waitOperation(ctx, done); err != nil {
				return err
			}
			continue
		}
		if controller.active == nil {
			lock := controller.slotLock
			controller.slotLock = nil
			controller.mu.Unlock()
			return lock.Release()
		}
		active := controller.active
		current := &operation{kind: operationStop, key: active.key, done: make(chan struct{})}
		controller.operation = current
		controller.mu.Unlock()

		stopErr := controller.quarantineUncertainNativeCleanup(active.instance.Stop(ctx))
		controller.mu.Lock()
		var lock *slotLifecycleLock
		if stopErr == nil {
			controller.active = nil
			lock = controller.slotLock
			controller.slotLock = nil
		} else if controller.active == active {
			controller.active.stopErr = stopErr
		}
		current.err = stopErr
		controller.operation = nil
		close(current.done)
		controller.mu.Unlock()
		if stopErr == nil {
			stopErr = lock.Release()
		}
		return stopErr
	}
}

func waitOperation(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func canonicalConfig(config Config) (Config, error) {
	if !slotIDPattern.MatchString(config.SlotID) {
		return Config{}, fmt.Errorf("managed runtime slot ID must be a lowercase DNS label")
	}
	if config.Generation == 0 {
		return Config{}, fmt.Errorf("managed runtime slot generation must be greater than zero")
	}
	if config.Runtime != materialize.ProviderCodex && config.Runtime != materialize.ProviderClaude {
		return Config{}, fmt.Errorf("managed runtime provider must be codex or claude")
	}
	contract, err := managedruntimecontract.Normalize(config.RuntimeContract)
	if err != nil {
		return Config{}, err
	}
	if (contract == managedruntimecontract.KagentCodexV1 && config.Runtime != materialize.ProviderCodex) ||
		(contract == managedruntimecontract.KagentClaudeV1 && config.Runtime != materialize.ProviderClaude) {
		return Config{}, fmt.Errorf("kagent external runtime contract does not match the selected provider")
	}
	config.RuntimeContract = contract
	if err := requireNormalizedAbsolute(config.SlotDirectory, "managed runtime slot directory"); err != nil {
		return Config{}, err
	}
	if filepath.Base(config.SlotDirectory) != config.SlotID {
		return Config{}, fmt.Errorf("managed runtime slot directory basename must match slot ID")
	}

	switch config.Launcher {
	case runner.ModeNative:
		if config.Docker != (DockerConfig{}) {
			return Config{}, fmt.Errorf("native managed runtime must not contain Docker policy")
		}
		if err := requireNormalizedAbsolute(config.Workspace, "native managed runtime workspace"); err != nil {
			return Config{}, err
		}
		if !pinnedImagePattern.MatchString(config.Native.Image) {
			return Config{}, fmt.Errorf("native managed runtime image mapping must be digest-pinned")
		}
		if err := requireNormalizedAbsolute(config.Native.Executable, "native managed runtime executable"); err != nil {
			return Config{}, err
		}
		if err := requireNormalizedAbsolute(config.Native.ProviderExecutable, "native managed provider executable"); err != nil {
			return Config{}, err
		}
		if err := requireNormalizedAbsolute(config.Native.ProviderHome, "native managed provider home"); err != nil {
			return Config{}, err
		}
		if managedruntimecontract.IsKagentExternal(contract) && filepath.Base(config.Native.ProviderHome) != config.SlotID {
			return Config{}, fmt.Errorf("kagent external runtime requires a dedicated per-slot provider home")
		}
		if err := validateFixedArguments(config.Native.Arguments); err != nil {
			return Config{}, err
		}
		if managedruntimecontract.IsKagentExternal(contract) && len(config.Native.Arguments) != 0 {
			return Config{}, fmt.Errorf("kagent external runtime arguments are constructed by the owner binding")
		}
		if config.Native.HostFilesystemAccess != "" && config.Native.HostFilesystemAccess != managedruntimepolicy.HostFilesystemAccessRead {
			return Config{}, fmt.Errorf("native host filesystem access policy is invalid")
		}
		if managedruntimecontract.IsKagentExternal(contract) && config.Native.HostFilesystemAccess != managedruntimepolicy.HostFilesystemAccessRead {
			return Config{}, fmt.Errorf("kagent external native runtime requires explicit local-owner host-read consent")
		}
		if !managedruntimecontract.IsKagentExternal(contract) && config.Native.HostFilesystemAccess != "" {
			return Config{}, fmt.Errorf("native host filesystem access policy is supported only by kagent external runtimes")
		}
		if err := validateReadinessURL(config.Native.ReadinessURL); err != nil {
			return Config{}, err
		}
		if managedruntimecontract.IsKagentExternal(contract) {
			readinessURL, err := url.Parse(config.Native.ReadinessURL)
			if err != nil || readinessURL.Hostname() != "127.0.0.1" {
				return Config{}, fmt.Errorf("kagent external readiness URL must use the literal 127.0.0.1 host")
			}
		}
		stop, err := canonicalStopTimeout(config.Native.StopTimeout)
		if err != nil {
			return Config{}, err
		}
		config.Native.StopTimeout = stop
		config.Native.Arguments = slices.Clone(config.Native.Arguments)
	case runner.ModeDocker:
		if contract != managedruntimecontract.ClientLocalV2 {
			return Config{}, fmt.Errorf("kagent external runtime contract requires the native launcher")
		}
		if !emptyNativeConfig(config.Native) {
			return Config{}, fmt.Errorf("Docker managed runtime must not contain native policy")
		}
		if config.Workspace != "" {
			return Config{}, fmt.Errorf("Docker managed runtime cannot accept an unmounted workspace")
		}
		if strings.ContainsAny(config.SlotDirectory, ",\r\n") {
			return Config{}, fmt.Errorf("Docker managed runtime slot directory cannot be represented by the fixed mount contract")
		}
		if !pinnedImagePattern.MatchString(config.Docker.Image) {
			return Config{}, fmt.Errorf("Docker managed runtime owner image must be digest-pinned")
		}
		if strings.TrimSpace(config.Docker.Executable) == "" || strings.TrimSpace(config.Docker.Executable) != config.Docker.Executable || strings.ContainsRune(config.Docker.Executable, '\x00') {
			return Config{}, fmt.Errorf("Docker managed runtime executable is required")
		}
		if config.Docker.Network != "bridge" {
			return Config{}, fmt.Errorf("Docker managed runtime supports only the explicit bridge network policy")
		}
		stop, err := canonicalStopTimeout(config.Docker.StopTimeout)
		if err != nil {
			return Config{}, err
		}
		config.Docker.StopTimeout = stop
	default:
		return Config{}, fmt.Errorf("managed runtime launcher must be native or docker")
	}
	return config, nil
}

func emptyNativeConfig(config NativeConfig) bool {
	return config.Image == "" && config.Executable == "" && config.ProviderExecutable == "" && config.ProviderHome == "" &&
		config.Arguments == nil && config.ReadinessURL == "" && config.StopTimeout == 0 && config.HostFilesystemAccess == ""
}

func canonicalStopTimeout(value time.Duration) (time.Duration, error) {
	if value == 0 {
		return defaultStopTimeout, nil
	}
	if value < time.Second || value > maximumStopTimeout {
		return 0, fmt.Errorf("managed runtime stop timeout must be between one second and five minutes")
	}
	return value, nil
}

func requireNormalizedAbsolute(value, label string) error {
	if strings.TrimSpace(value) == "" || !filepath.IsAbs(value) || filepath.Clean(value) != value || strings.ContainsRune(value, '\x00') {
		return fmt.Errorf("%s must be an absolute normalized path", label)
	}
	return nil
}

func validateFixedArguments(arguments []string) error {
	for _, argument := range arguments {
		if strings.ContainsRune(argument, '\x00') {
			return fmt.Errorf("native managed runtime argument contains an invalid character")
		}
	}
	return nil
}

func validateReadinessURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "http" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != readinessPath {
		return fmt.Errorf("native managed runtime readiness URL must be an exact loopback HTTP /readyz URL")
	}
	host, port, err := net.SplitHostPort(parsed.Host)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() || port == "" {
		return fmt.Errorf("native managed runtime readiness URL must contain a loopback IP and explicit port")
	}
	parsedPort, err := strconv.ParseUint(port, 10, 16)
	if err != nil || parsedPort == 0 {
		return fmt.Errorf("native managed runtime readiness URL must contain a valid explicit port")
	}
	return nil
}

func validateActivation(config Config, activation managedherder.Activation) (string, error) {
	if activation.Runtime != config.Runtime {
		return "", fmt.Errorf("managed runtime activation provider does not match local owner policy")
	}
	if !pinnedImagePattern.MatchString(activation.Image) {
		return "", fmt.Errorf("managed runtime activation image must be digest-pinned")
	}
	if config.Launcher == runner.ModeNative && activation.Image != config.Native.Image {
		return "", fmt.Errorf("managed runtime activation image has no approved native mapping")
	}
	if config.Launcher == runner.ModeDocker && activation.Image != config.Docker.Image {
		return "", fmt.Errorf("managed runtime activation image has no approved Docker mapping")
	}
	if activation.CPUMillis < 0 || activation.MemoryBytes < 0 {
		return "", fmt.Errorf("managed runtime activation resources must not be negative")
	}
	if config.Launcher == runner.ModeNative && (activation.CPUMillis != 0 || activation.MemoryBytes != 0) {
		return "", fmt.Errorf("native managed runtime cannot enforce WorkloadSpec CPU or memory limits")
	}
	allowedSkillRepositoryPrefix := ""
	if managedruntimecontract.IsKagentExternal(config.RuntimeContract) && config.Native.HostFilesystemAccess == managedruntimepolicy.HostFilesystemAccessRead {
		prefix, err := managedconfig.SkillRepositoryPrefixForRuntimeImage(activation.Image)
		if err != nil {
			return "", fmt.Errorf("derive owner-approved skill repository prefix: %w", err)
		}
		allowedSkillRepositoryPrefix = prefix
	}
	if err := validateRuntimeConfig(activation.ConfigJSON, config.Runtime, config.RuntimeContract, allowedSkillRepositoryPrefix); err != nil {
		return "", err
	}
	if err := validateAgentCard(activation.AgentCardJSON); err != nil {
		return "", err
	}
	if err := validateActivationIdentity(activation); err != nil {
		return "", err
	}
	want, err := activationDigest(activation)
	if err != nil {
		return "", err
	}
	if activation.Digest() != want {
		return "", fmt.Errorf("managed runtime activation digest is invalid")
	}
	if _, err := validateTerminationDigest(activation); err != nil {
		return "", err
	}
	return want, nil
}

func validateRuntimeConfig(raw []byte, runtime materialize.Provider, contract managedruntimecontract.Contract, allowedSkillRepositoryPrefix string) error {
	normalized, err := managedruntimecontract.Normalize(contract)
	if err != nil {
		return err
	}
	switch normalized {
	case managedruntimecontract.ClientLocalV2:
		return validatePortableConfig(raw, runtime)
	case managedruntimecontract.KagentCodexV1:
		if runtime != materialize.ProviderCodex {
			return fmt.Errorf("kagent Codex config requires the codex provider")
		}
		if err := managedconfig.ValidateKagentCodexPortableV2ForRepositoryPrefix(raw, allowedSkillRepositoryPrefix); err != nil {
			return fmt.Errorf("managed runtime kagent Codex config is invalid: %w", err)
		}
		return nil
	case managedruntimecontract.KagentClaudeV1:
		if runtime != materialize.ProviderClaude {
			return fmt.Errorf("kagent Claude config requires the claude provider")
		}
		if err := managedconfig.ValidateKagentClaudePortableV2ForRepositoryPrefix(raw, allowedSkillRepositoryPrefix); err != nil {
			return fmt.Errorf("managed runtime kagent Claude config is invalid: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("managed runtime contract is unsupported")
	}
}

func validateTerminationDigest(activation managedherder.Activation) (string, error) {
	want, err := activationTerminationDigest(activation)
	if err != nil {
		return "", err
	}
	if activation.TerminationDigest() != want {
		return "", fmt.Errorf("managed runtime termination digest is invalid")
	}
	return want, nil
}

func validateActivationIdentity(activation managedherder.Activation) error {
	if parsed, err := uuid.Parse(activation.TargetWorkerUID); err != nil || parsed.String() != activation.TargetWorkerUID {
		return fmt.Errorf("managed runtime target Worker UID is invalid")
	}
	if parsed, err := uuid.Parse(activation.ActorUID); err != nil || parsed.String() != activation.ActorUID {
		return fmt.Errorf("managed runtime Actor UID is invalid")
	}
	for _, value := range []string{activation.Atespace, activation.ActorName, activation.TemplateNamespace, activation.TemplateName} {
		if !objectNamePattern.MatchString(value) {
			return fmt.Errorf("managed runtime activation object identity is invalid")
		}
	}
	return nil
}

type portableConfig struct {
	Version string               `json:"version"`
	Runtime materialize.Provider `json:"runtime"`
	Root    portableAgent        `json:"root"`
}

type portableAgent struct {
	TemplateName string            `json:"templateName"`
	Description  string            `json:"description,omitempty"`
	Instruction  string            `json:"instruction,omitempty"`
	Model        portableModel     `json:"model"`
	MCPGrants    []json.RawMessage `json:"mcpGrants,omitempty"`
	Skills       []json.RawMessage `json:"skills,omitempty"`
	Plugins      []json.RawMessage `json:"plugins,omitempty"`
	SharedAgents []json.RawMessage `json:"sharedAgents,omitempty"`
}

type portableModel struct {
	Provider        string `json:"provider"`
	Name            string `json:"name"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	ServiceTier     string `json:"serviceTier,omitempty"`
}

func validatePortableConfig(raw []byte, runtime materialize.Provider) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var config portableConfig
	if err := decoder.Decode(&config); err != nil {
		return fmt.Errorf("managed runtime portable config is invalid")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("managed runtime portable config is invalid")
	}
	if config.Version != activationConfigVersion || config.Runtime != runtime || !objectNamePattern.MatchString(config.Root.TemplateName) {
		return fmt.Errorf("managed runtime portable config does not match the local runtime")
	}
	if len(config.Root.MCPGrants) != 0 || len(config.Root.Skills) != 0 || len(config.Root.Plugins) != 0 || len(config.Root.SharedAgents) != 0 {
		return ErrUnsupportedInput
	}
	wantProvider := "OpenAI"
	if runtime == materialize.ProviderClaude {
		wantProvider = "Anthropic"
	}
	if config.Root.Model.Provider != wantProvider || errUnsafeIdentifier(config.Root.Model.Name, 256) {
		return fmt.Errorf("managed runtime portable model is invalid")
	}
	if runtime == materialize.ProviderClaude && (config.Root.Model.ReasoningEffort != "" || config.Root.Model.ServiceTier != "") {
		return fmt.Errorf("managed runtime Claude effort and service tier are unsupported")
	}
	if runtime == materialize.ProviderCodex && config.Root.Model.ReasoningEffort != "" {
		if !modelEffortPattern.MatchString(config.Root.Model.ReasoningEffort) || !slices.Contains([]string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}, config.Root.Model.ReasoningEffort) {
			return fmt.Errorf("managed runtime Codex effort is invalid")
		}
	}
	if runtime == materialize.ProviderCodex && config.Root.Model.ServiceTier != "" && config.Root.Model.ServiceTier != "fast" {
		return fmt.Errorf("managed runtime Codex service tier is invalid")
	}
	canonical, err := json.Marshal(config)
	if err != nil || !bytes.Equal(raw, canonical) {
		return fmt.Errorf("managed runtime portable config must be canonical JSON")
	}
	return nil
}

func errUnsafeIdentifier(value string, maximum int) bool {
	return value == "" || len(value) > maximum || strings.IndexFunc(value, func(character rune) bool {
		return unicode.IsControl(character) || unicode.IsSpace(character)
	}) >= 0
}

func validateAgentCard(raw []byte) error {
	if len(raw) == 0 || bytes.IndexAny(raw, "\x00\r\n") >= 0 {
		return fmt.Errorf("managed runtime Agent Card is invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var object map[string]json.RawMessage
	if err := decoder.Decode(&object); err != nil || len(object) == 0 {
		return fmt.Errorf("managed runtime Agent Card is invalid")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("managed runtime Agent Card is invalid")
	}
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return fmt.Errorf("managed runtime Agent Card is invalid")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil || !bytes.Equal(compact.Bytes(), raw) {
		return fmt.Errorf("managed runtime Agent Card must be compact JSON")
	}
	return nil
}

func rejectDuplicateJSONKeys(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var walk func() error
	walk = func() error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delimiter, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delimiter {
		case '{':
			seen := map[string]struct{}{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok {
					return fmt.Errorf("object key is invalid")
				}
				if _, duplicate := seen[name]; duplicate {
					return fmt.Errorf("duplicate object key")
				}
				seen[name] = struct{}{}
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = decoder.Token()
			return err
		case '[':
			for decoder.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = decoder.Token()
			return err
		default:
			return fmt.Errorf("invalid JSON delimiter")
		}
	}
	return walk()
}

func activationDigest(activation managedherder.Activation) (string, error) {
	raw, err := json.Marshal(struct {
		TargetWorkerUID   string               `json:"targetWorkerUid"`
		Atespace          string               `json:"atespace"`
		ActorName         string               `json:"actorName"`
		ActorUID          string               `json:"actorUid"`
		TemplateNamespace string               `json:"templateNamespace"`
		TemplateName      string               `json:"templateName"`
		Runtime           materialize.Provider `json:"runtime"`
		Image             string               `json:"image"`
		ConfigJSON        json.RawMessage      `json:"config"`
		AgentCardJSON     json.RawMessage      `json:"agentCard"`
		CPUMillis         int64                `json:"cpuMillis"`
		MemoryBytes       int64                `json:"memoryBytes"`
	}{
		TargetWorkerUID: activation.TargetWorkerUID, Atespace: activation.Atespace, ActorName: activation.ActorName, ActorUID: activation.ActorUID,
		TemplateNamespace: activation.TemplateNamespace, TemplateName: activation.TemplateName, Runtime: activation.Runtime,
		Image: activation.Image, ConfigJSON: activation.ConfigJSON, AgentCardJSON: activation.AgentCardJSON,
		CPUMillis: activation.CPUMillis, MemoryBytes: activation.MemoryBytes,
	})
	if err != nil {
		return "", fmt.Errorf("encode managed runtime activation identity: %w", err)
	}
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func activationTerminationDigest(activation managedherder.Activation) (string, error) {
	raw, err := json.Marshal(struct {
		TargetWorkerUID   string               `json:"targetWorkerUid"`
		Atespace          string               `json:"atespace"`
		ActorName         string               `json:"actorName"`
		ActorUID          string               `json:"actorUid"`
		TemplateNamespace string               `json:"templateNamespace"`
		TemplateName      string               `json:"templateName"`
		Runtime           materialize.Provider `json:"runtime"`
		Image             string               `json:"image"`
		ConfigJSON        json.RawMessage      `json:"config"`
		AgentCardJSON     json.RawMessage      `json:"agentCard"`
	}{
		TargetWorkerUID: activation.TargetWorkerUID, Atespace: activation.Atespace, ActorName: activation.ActorName, ActorUID: activation.ActorUID,
		TemplateNamespace: activation.TemplateNamespace, TemplateName: activation.TemplateName, Runtime: activation.Runtime,
		Image: activation.Image, ConfigJSON: activation.ConfigJSON, AgentCardJSON: activation.AgentCardJSON,
	})
	if err != nil {
		return "", fmt.Errorf("encode managed runtime termination identity: %w", err)
	}
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func policyDigest(config Config) string {
	raw, _ := json.Marshal(struct {
		PolicyVersion     string               `json:"policyVersion"`
		SlotID            string               `json:"slotId"`
		Generation        uint64               `json:"generation"`
		Runtime           materialize.Provider `json:"runtime"`
		Launcher          runner.Mode          `json:"launcher"`
		DockerCommand     string               `json:"dockerCommand,omitempty"`
		DockerImage       string               `json:"dockerImage,omitempty"`
		Network           string               `json:"network,omitempty"`
		StopTimeoutNanos  int64                `json:"stopTimeoutNanos,omitempty"`
		DockerInput       string               `json:"dockerInput,omitempty"`
		DockerImageABI    string               `json:"dockerImageAbi,omitempty"`
		DockerEntrypoint  string               `json:"dockerEntrypoint,omitempty"`
		DockerRuntimeArgv []string             `json:"dockerRuntimeArgv,omitempty"`
	}{
		dockerSandboxPolicyVersion, config.SlotID, config.Generation, config.Runtime, config.Launcher,
		config.Docker.Executable, config.Docker.Image, config.Docker.Network, config.Docker.StopTimeout.Nanoseconds(), dockerInputContractVersion,
		dockerImageContractVersion, dockerRuntimeEntrypoint, dockerRuntimeCommand(),
	})
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:])
}

func boundedContext(parent context.Context, maximum time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := parent.Deadline(); ok && time.Until(deadline) <= maximum {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, maximum)
}

func readinessContext(parent context.Context) (context.Context, context.CancelFunc) {
	return boundedContext(parent, readinessTimeout)
}

func newReadinessToken() (string, error) {
	return newManagedRuntimeToken("readiness")
}

func newTransportToken() (string, error) {
	return newManagedRuntimeToken("transport")
}

func newManagedRuntimeToken(purpose string) (string, error) {
	raw := make([]byte, 32)
	if _, err := io.ReadFull(cryptorand.Reader, raw); err != nil {
		return "", fmt.Errorf("generate managed runtime %s token: %w", purpose, err)
	}
	return hex.EncodeToString(raw), nil
}

func stopContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return boundedContext(parent, timeout)
}

var _ managedherder.RuntimeController = (*SlotController)(nil)
var _ substrateclient.ActorRuntimeDialer = (*SlotController)(nil)
