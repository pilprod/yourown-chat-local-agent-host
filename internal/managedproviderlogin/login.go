// Package managedproviderlogin runs one explicit, device-owner provider login
// for one authoritatively bound native slot. It has no Broker, cluster-profile,
// desired-state, or reconnect surface and never reads provider credentials.
package managedproviderlogin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedslotlock"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/manageduserhome"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

var ErrLoginFailed = errors.New("managed provider login failed")

// Streams are connected directly to the provider CLI. Login never captures or
// interprets their content.
type Streams struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Request selects exactly one slot from a freshly bound owner plan. DeviceAuth
// is a Codex-only, explicit opt-in for the beta headless flow.
type Request struct {
	BoundPlan  managedruntimepolicy.BoundPlan
	SlotID     string
	DeviceAuth bool
	Streams    Streams
}

// Dependencies isolate process execution and the narrow ambient environment
// allowlist from the owner-authority validation.
type Dependencies struct {
	Executor  runner.Executor
	LookupEnv func(string) (string, bool)
}

var ambientEnvironmentAllowlist = []string{
	"TERM", "COLORTERM", "LANG", "LC_ALL", "LC_CTYPE",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
}

var codexCAEnvironmentAllowlist = []string{
	"CODEX_CA_CERTIFICATE", "SSL_CERT_FILE", "SSL_CERT_DIR",
}

const codexFileCredentialStoreOverride = `cli_auth_credentials_store="file"`

const processGroupExitTimeout = 5 * time.Second

// Login validates the prepared owner paths and exact native executable before
// starting the provider's interactive login command without a shell. Provider
// output stays attached to the supplied streams and is never returned in an
// error. Provider credentials are never enumerated or opened; only the fixed
// empty managed ownership marker may be created or validated.
func Login(ctx context.Context, request Request, deps Dependencies) (returnErr error) {
	if ctx == nil {
		return fmt.Errorf("managed provider login context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if deps.Executor == nil || deps.LookupEnv == nil {
		return fmt.Errorf("managed provider login dependencies are incomplete")
	}
	if request.Streams.Stdin == nil || request.Streams.Stdout == nil || request.Streams.Stderr == nil {
		return fmt.Errorf("managed provider login interactive streams are required")
	}

	slot, err := selectExactNativeSlot(request.BoundPlan, request.SlotID)
	if err != nil {
		return err
	}
	arguments, err := loginArguments(slot.Runtime, request.DeviceAuth)
	if err != nil {
		return err
	}
	normalizedContract, err := managedruntimecontract.Normalize(slot.RuntimeContract)
	if err != nil {
		return err
	}
	slot.RuntimeContract = normalizedContract
	if _, _, err := providerHomeMarker(slot.Runtime, slot.RuntimeContract); err != nil {
		return err
	}
	slotLock, err := managedslotlock.Acquire(slot.ID, slot.SlotDirectory)
	if err != nil {
		return fmt.Errorf("managed provider login could not acquire slot lifecycle ownership: %w", err)
	}
	defer func() {
		if err := slotLock.Release(); err != nil && returnErr == nil {
			returnErr = fmt.Errorf("%w: release slot lifecycle ownership", ErrLoginFailed)
		}
	}()
	prepared, err := validatePreparedSlot(slot)
	if err != nil {
		return err
	}
	providerHome, err := pinProviderHomeForLogin(prepared.providerHome)
	if err != nil {
		return err
	}
	defer func() {
		if err := providerHome.Close(); err != nil && returnErr == nil {
			returnErr = fmt.Errorf("%w: close pinned provider home", ErrLoginFailed)
		}
	}()
	executable, err := deps.Executor.LookPath(slot.Native.ProviderExecutable)
	if err != nil {
		return fmt.Errorf("resolve exact managed provider executable: %w", ErrLoginFailed)
	}
	if executable != slot.Native.ProviderExecutable || !filepath.IsAbs(executable) || filepath.Clean(executable) != executable {
		return fmt.Errorf("resolved managed provider executable does not match owner runtime policy")
	}
	if err := validateTrustedProviderExecutable(executable); err != nil {
		return err
	}
	for _, writableBoundary := range []string{slot.SlotDirectory, slot.WorkspaceDirectory, slot.ProviderHome} {
		if pathContains(writableBoundary, executable) {
			return fmt.Errorf("managed provider executable must remain outside every agent-writable boundary")
		}
	}

	environment, err := loginEnvironment(slot.Runtime, slot.RuntimeContract, prepared, deps.LookupEnv)
	if err != nil {
		return err
	}
	command := runner.Command{
		Path: executable, Arguments: arguments, Directory: prepared.slotHome,
		Environment: environment, Stdin: request.Streams.Stdin,
		Stdout: request.Streams.Stdout, Stderr: request.Streams.Stderr,
	}
	if err := emitClaudeCredentialIsolationWarning(runtime.GOOS, slot.Runtime, request.Streams.Stderr); err != nil {
		return err
	}
	process, err := deps.Executor.Start(ctx, command)
	if err != nil || process == nil {
		return ErrLoginFailed
	}

	select {
	case <-process.Done():
		processErr := process.Err()
		if cleanupErr := quiesceCompletedProcess(process); cleanupErr != nil {
			if quarantineErr := slotLock.Quarantine(); quarantineErr != nil {
				return fmt.Errorf("%w: process-group cleanup and durable slot quarantine failed", ErrLoginFailed)
			}
			return fmt.Errorf("%w: managed provider login process-group cleanup failed", ErrLoginFailed)
		}
		sealErr := providerHome.Reseal(slot.Runtime, slot.RuntimeContract)
		if processErr != nil || sealErr != nil {
			if sealErr != nil {
				return fmt.Errorf("%w: secure provider home after login: %v", ErrLoginFailed, sealErr)
			}
			return ErrLoginFailed
		}
		return nil
	case <-ctx.Done():
		if cleanupErr := cancelProcess(process, slot.StopTimeout); cleanupErr != nil {
			if quarantineErr := slotLock.Quarantine(); quarantineErr != nil {
				return fmt.Errorf("%w; process-group cleanup and durable slot quarantine failed", ctx.Err())
			}
			return fmt.Errorf("%w; managed provider login process-group cleanup failed", ctx.Err())
		}
		if sealErr := providerHome.Reseal(slot.Runtime, slot.RuntimeContract); sealErr != nil {
			return fmt.Errorf("%w; managed provider home could not be secured after cancellation", ctx.Err())
		}
		return ctx.Err()
	}
}

func quiesceCompletedProcess(process runner.Process) error {
	if process == nil {
		return errors.New("provider login process is missing")
	}
	// Done proves only that the process-group leader was reaped. Kill still
	// targets the complete group, preventing surviving descendants from racing
	// the credential-home reseal.
	if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return errors.New("provider login process group could not be killed")
	}
	return waitForProcessGroupExit(process)
}

func waitForProcessGroupExit(process runner.Process) error {
	waiter, ok := process.(runner.ProcessGroupWaiter)
	if !ok {
		return errors.New("provider login executor cannot prove process-group exit")
	}
	if err := waiter.WaitForProcessGroupExit(processGroupExitTimeout); err != nil {
		return errors.New("provider login process group did not quiesce")
	}
	return nil
}

func providerHomeMarker(provider materialize.Provider, contract managedruntimecontract.Contract) (string, bool, error) {
	normalized, err := managedruntimecontract.Normalize(contract)
	if err != nil {
		return "", false, err
	}
	if !managedruntimecontract.IsKagentExternal(normalized) {
		return "", false, nil
	}
	switch {
	case provider == materialize.ProviderCodex && normalized == managedruntimecontract.KagentCodexV1:
		return ".yourown-chat-managed-codex-home", true, nil
	case provider == materialize.ProviderClaude && normalized == managedruntimecontract.KagentClaudeV1:
		return ".yourown-chat-managed-claude-home", true, nil
	default:
		return "", false, fmt.Errorf("managed provider and runtime contract do not match")
	}
}

func selectExactNativeSlot(bound managedruntimepolicy.BoundPlan, slotID string) (managedruntimepolicy.BoundSlot, error) {
	if slotID == "" || strings.TrimSpace(slotID) != slotID {
		return managedruntimepolicy.BoundSlot{}, fmt.Errorf("managed provider login requires an exact slot ID")
	}
	var selected *managedruntimepolicy.BoundSlot
	for index := range bound.Slots {
		if bound.Slots[index].ID != slotID {
			continue
		}
		if selected != nil {
			return managedruntimepolicy.BoundSlot{}, fmt.Errorf("managed provider login slot ID is ambiguous")
		}
		copy := bound.Slots[index]
		selected = &copy
	}
	if selected == nil {
		return managedruntimepolicy.BoundSlot{}, fmt.Errorf("managed provider login slot is not in the owner-bound plan")
	}
	if selected.Launcher != runner.ModeNative || selected.Native == nil || selected.Docker != nil {
		return managedruntimepolicy.BoundSlot{}, fmt.Errorf("managed provider login is available only for an owner-bound native slot")
	}
	selected.Native = &managedruntimepolicy.BoundNative{
		RuntimeExecutable:  selected.Native.RuntimeExecutable,
		ProviderExecutable: selected.Native.ProviderExecutable,
		FixedArgs:          slices.Clone(selected.Native.FixedArgs),
		ListenAddress:      selected.Native.ListenAddress,
		ReadinessURL:       selected.Native.ReadinessURL,
	}
	return *selected, nil
}

func loginArguments(provider materialize.Provider, deviceAuth bool) ([]string, error) {
	switch provider {
	case materialize.ProviderCodex:
		arguments := []string{"login", "--config", codexFileCredentialStoreOverride}
		if deviceAuth {
			arguments = append(arguments, "--device-auth")
		}
		return arguments, nil
	case materialize.ProviderClaude:
		if deviceAuth {
			return nil, fmt.Errorf("--device-auth is supported only for a Codex slot")
		}
		return []string{"auth", "login"}, nil
	default:
		return nil, fmt.Errorf("managed provider login slot has an unsupported provider")
	}
}

func claudeCredentialIsolationWarning(goos string, provider materialize.Provider) string {
	if goos != "darwin" || provider != materialize.ProviderClaude {
		return ""
	}
	return "warning: Claude OAuth credentials on macOS use the current user's Keychain identity and are shared across managed Claude slots for that OS user"
}

func emitClaudeCredentialIsolationWarning(goos string, provider materialize.Provider, stderr io.Writer) error {
	warning := claudeCredentialIsolationWarning(goos, provider)
	if warning == "" {
		return nil
	}
	if _, err := fmt.Fprintln(stderr, warning); err != nil {
		return fmt.Errorf("emit required managed Claude credential-isolation warning: %w", ErrLoginFailed)
	}
	return nil
}

type preparedSlot struct {
	slotHome     string
	providerHome string
}

func validatePreparedSlot(slot managedruntimepolicy.BoundSlot) (preparedSlot, error) {
	if err := requireNormalizedAbsolute(slot.WorkspaceDirectory, "managed provider login workspace"); err != nil {
		return preparedSlot{}, err
	}
	capacityRoot := filepath.Dir(filepath.Dir(slot.SlotDirectory))
	if filepath.Base(slot.SlotDirectory) != slot.ID || filepath.Base(slot.ProviderHome) != slot.ID ||
		slot.SlotDirectory != filepath.Join(capacityRoot, "slots", slot.ID) ||
		slot.WorkspaceDirectory != filepath.Join(capacityRoot, "workspaces", slot.ID) {
		return preparedSlot{}, fmt.Errorf("managed provider login slot paths do not match the exact slot ID")
	}
	slotDirectory, err := canonicalOwnerPrivateDirectory(slot.SlotDirectory, "managed provider login slot directory")
	if err != nil {
		return preparedSlot{}, err
	}
	slotHome, err := canonicalOwnerPrivateDirectory(filepath.Join(slotDirectory, "home"), "managed provider login slot home")
	if err != nil {
		return preparedSlot{}, err
	}
	providerHome, err := canonicalOwnerPrivateDirectory(slot.ProviderHome, "managed provider login provider home")
	if err != nil {
		return preparedSlot{}, err
	}
	if pathContains(slotDirectory, providerHome) || pathContains(providerHome, slotDirectory) ||
		pathContains(slot.WorkspaceDirectory, providerHome) || pathContains(providerHome, slot.WorkspaceDirectory) {
		return preparedSlot{}, fmt.Errorf("managed provider login provider home must remain isolated from slot and workspace paths")
	}
	return preparedSlot{slotHome: slotHome, providerHome: providerHome}, nil
}

func loginEnvironment(provider materialize.Provider, contract managedruntimecontract.Contract, prepared preparedSlot, lookup func(string) (string, bool)) ([]string, error) {
	return loginEnvironmentForPlatform(runtime.GOOS, provider, contract, prepared, lookup, manageduserhome.Current)
}

func loginEnvironmentForPlatform(
	goos string,
	provider materialize.Provider,
	contract managedruntimecontract.Contract,
	prepared preparedSlot,
	lookup func(string) (string, bool),
	currentUserHome func() (string, error),
) ([]string, error) {
	environment := make([]string, 0, len(ambientEnvironmentAllowlist)+8)
	for _, name := range ambientEnvironmentAllowlist {
		if value, ok := lookup(name); ok {
			environment = append(environment, name+"="+value)
		}
	}
	if provider == materialize.ProviderCodex {
		for _, name := range codexCAEnvironmentAllowlist {
			value, ok := lookup(name)
			if !ok {
				continue
			}
			if err := validateCAEnvironment(name, value); err != nil {
				return nil, err
			}
			environment = append(environment, name+"="+value)
		}
	}
	home := prepared.slotHome
	if goos == "darwin" && provider == materialize.ProviderClaude && contract == managedruntimecontract.KagentClaudeV1 {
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
		"TMPDIR="+prepared.slotHome,
		"TMP="+prepared.slotHome,
		"TEMP="+prepared.slotHome,
		"DISABLE_AUTOUPDATER=1",
	)
	switch provider {
	case materialize.ProviderCodex:
		environment = append(environment, "CODEX_HOME="+prepared.providerHome)
	case materialize.ProviderClaude:
		environment = append(environment, "CLAUDE_CONFIG_DIR="+prepared.providerHome)
	default:
		return nil, fmt.Errorf("managed provider login slot has an unsupported provider")
	}
	return environment, nil
}

func validateCAEnvironment(name, value string) error {
	if strings.TrimSpace(value) == "" || !filepath.IsAbs(value) || filepath.Clean(value) != value || strings.ContainsRune(value, '\x00') {
		return fmt.Errorf("managed provider login %s must name an absolute normalized path", name)
	}
	if name == "SSL_CERT_DIR" {
		_, err := canonicalTrustedDirectory(value, "managed provider login SSL certificate directory")
		return err
	}
	return validateTrustedRegularFile(value, "managed provider login CA certificate file", false)
}

func cancelProcess(process runner.Process, timeout time.Duration) error {
	if process == nil {
		return nil
	}
	if timeout <= 0 || timeout > 5*time.Minute {
		timeout = 5 * time.Second
	}
	if err := process.Terminate(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		if killErr := process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			return errors.New("provider login process group could not be terminated")
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-process.Done():
		// The leader may exit while descendants remain in the process group.
		if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return errors.New("provider login process group could not be killed")
		}
		return waitForProcessGroupExit(process)
	case <-timer.C:
		if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return errors.New("provider login process group could not be killed")
		}
		cleanup := time.NewTimer(5 * time.Second)
		defer cleanup.Stop()
		select {
		case <-process.Done():
			return waitForProcessGroupExit(process)
		case <-cleanup.C:
			return errors.New("provider login process group did not exit")
		}
	}
}
