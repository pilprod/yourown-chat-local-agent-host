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

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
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

// Login validates the prepared owner paths and exact native executable before
// starting the provider's interactive login command without a shell. Provider
// output stays attached to the supplied streams and is never returned in an
// error. Provider homes are inspected only as directories; their contents are
// never enumerated or opened.
func Login(ctx context.Context, request Request, deps Dependencies) error {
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
	prepared, err := validatePreparedSlot(slot)
	if err != nil {
		return err
	}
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

	environment, err := loginEnvironment(slot.Runtime, prepared, deps.LookupEnv)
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
		if process.Err() != nil {
			return ErrLoginFailed
		}
		return nil
	case <-ctx.Done():
		if cleanupErr := cancelProcess(process, slot.StopTimeout); cleanupErr != nil {
			return fmt.Errorf("%w; managed provider login process-group cleanup failed", ctx.Err())
		}
		return ctx.Err()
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

func loginEnvironment(provider materialize.Provider, prepared preparedSlot, lookup func(string) (string, bool)) ([]string, error) {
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
	environment = append(environment,
		"HOME="+prepared.slotHome,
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
		return nil
	case <-timer.C:
		if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return errors.New("provider login process group could not be killed")
		}
		cleanup := time.NewTimer(5 * time.Second)
		defer cleanup.Stop()
		select {
		case <-process.Done():
			return nil
		case <-cleanup.C:
			return errors.New("provider login process group did not exit")
		}
	}
}
