package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

var forbiddenNativeEnvironment = map[string]string{
	"AGENT_HOST_BEARER_TOKEN":    "use AGENT_HOST_BEARER_TOKEN_FILE instead of a raw host credential",
	"AGENT_HOST_CONNECTOR_TOKEN": "use AGENT_HOST_CONNECTOR_TOKEN_FILE instead of a raw connector credential",
	"BRIDGE_BEARER_TOKEN":        "use AGENT_HOST_BEARER_TOKEN_FILE instead of a raw host credential",
	"OPENAI_API_KEY":             "provider authentication belongs to the installed Codex client",
	"ANTHROPIC_API_KEY":          "provider authentication belongs to the installed Claude client",
	"CLAUDE_CODE_OAUTH_TOKEN":    "provider authentication belongs to the installed Claude client",
}

var reservedNativeEnvironment = map[string]struct{}{
	"AGENT_HOST_INSTANCE_ID": {},
	"AGENT_HOST_WORKSPACE":   {},
	"BRIDGE_WORKSPACE":       {},
	"AGENT_HOST_STATE_FILE":  {},
	"BRIDGE_STATE_FILE":      {},
	"CODEX_HOME":             {},
	"CLAUDE_CONFIG_DIR":      {},
}

var nativeEnvironmentNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// NativeConfig configures a directly managed local-agent-host child process.
// Environment must contain configuration only; raw host and provider
// credentials are rejected. SlotDirectory must be an owner-private directory
// named after Config.InstanceID with owner-private codex and claude children.
// The runner derives the state file and provider-auth homes from that directory
// and adds the canonical instance identity and workspace.
type NativeConfig struct {
	Config        LogicalConfig
	Executable    string
	Arguments     []string
	Environment   []string
	SlotDirectory string
}

// NativeRunner manages one direct child process.
type NativeRunner struct {
	config   NativeConfig
	executor Executor

	mu      sync.Mutex
	process Process
	state   State
}

// NewNativeRunner constructs a native runner. Validation is explicit through
// Validate and also occurs before Start.
func NewNativeRunner(config NativeConfig, executor Executor) *NativeRunner {
	config.Arguments = cloneStrings(config.Arguments)
	config.Environment = cloneStrings(config.Environment)
	if canonical, err := canonicalLogicalConfig(config.Config, ModeNative); err == nil {
		config.Config = canonical
	}
	if canonical, err := canonicalNativeSlotDirectory(config.SlotDirectory, config.Config.InstanceID); err == nil {
		config.SlotDirectory = canonical
	}
	return &NativeRunner{config: config, executor: executor, state: StateStopped}
}

func (r *NativeRunner) LogicalConfig() LogicalConfig {
	return r.config.Config
}

func (r *NativeRunner) Validate(ctx context.Context) error {
	_, err := r.command(ctx)
	return err
}

func (r *NativeRunner) Start(ctx context.Context) error {
	command, err := r.command(ctx)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.process != nil || r.state == StateStarting || r.state == StateRunning || r.state == StateStopping {
		return ErrAlreadyRunning
	}
	r.state = StateStarting
	process, err := r.executor.Start(ctx, command)
	if err != nil {
		r.state = StateFailed
		return fmt.Errorf("start native runner: %w", err)
	}
	if process == nil {
		r.state = StateFailed
		return fmt.Errorf("start native runner: executor returned no process")
	}
	r.process = process
	r.state = StateRunning
	go r.observe(process)
	return nil
}

func (r *NativeRunner) Stop(ctx context.Context) error {
	r.mu.Lock()
	process := r.process
	if process == nil {
		if r.state != StateFailed {
			r.state = StateStopped
		}
		r.mu.Unlock()
		return nil
	}
	r.state = StateStopping
	r.mu.Unlock()

	if err := process.Terminate(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		r.mu.Lock()
		if r.process == process {
			r.state = StateFailed
		}
		r.mu.Unlock()
		return fmt.Errorf("terminate native runner: %w", err)
	}

	select {
	case <-process.Done():
		r.finish(process, true)
		return nil
	case <-ctx.Done():
		if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("kill native runner after stop timeout: %w", err)
		}
		return ctx.Err()
	}
}

func (r *NativeRunner) Status(context.Context) (Status, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return Status{State: r.state}, nil
}

func (r *NativeRunner) observe(process Process) {
	<-process.Done()
	r.finish(process, false)
}

func (r *NativeRunner) finish(process Process, stopped bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.process != process {
		return
	}
	r.process = nil
	if stopped || r.state == StateStopping || process.Err() == nil {
		r.state = StateStopped
		return
	}
	r.state = StateFailed
}

func (r *NativeRunner) command(ctx context.Context) (Command, error) {
	if err := ctx.Err(); err != nil {
		return Command{}, err
	}
	logical, err := canonicalLogicalConfig(r.config.Config, ModeNative)
	if err != nil {
		return Command{}, err
	}
	if r.executor == nil {
		return Command{}, fmt.Errorf("native runner executor is required")
	}
	if strings.TrimSpace(r.config.Executable) == "" {
		return Command{}, fmt.Errorf("native runner executable is required")
	}
	executable, err := r.executor.LookPath(r.config.Executable)
	if err != nil {
		return Command{}, err
	}
	config := r.config
	config.Config = logical
	environment, err := nativeEnvironment(config)
	if err != nil {
		return Command{}, err
	}
	return Command{
		Path:        executable,
		Arguments:   cloneStrings(r.config.Arguments),
		Directory:   logical.Workspace,
		Environment: environment,
	}, nil
}

func nativeEnvironment(config NativeConfig) ([]string, error) {
	slotDirectory, err := canonicalNativeSlotDirectory(config.SlotDirectory, config.Config.InstanceID)
	if err != nil {
		return nil, err
	}
	codexHome, err := canonicalPrivateDirectory(filepath.Join(slotDirectory, "codex"), "native Codex home")
	if err != nil {
		return nil, err
	}
	claudeConfig, err := canonicalPrivateDirectory(filepath.Join(slotDirectory, "claude"), "native Claude config directory")
	if err != nil {
		return nil, err
	}
	stateFile := filepath.Join(slotDirectory, "sessions.json")
	if _, statErr := os.Lstat(stateFile); statErr == nil {
		stateFile, err = canonicalSecureRegularFile(stateFile, "native state file", true)
		if err != nil {
			return nil, err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect native state file: %w", statErr)
	}

	seen := make(map[string]struct{}, len(config.Environment)+5)
	environment := make([]string, 0, len(config.Environment)+5)
	for _, entry := range config.Environment {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || !nativeEnvironmentNamePattern.MatchString(name) {
			return nil, fmt.Errorf("native runner environment entries must use NAME=VALUE form")
		}
		canonicalName := strings.ToUpper(name)
		if _, exists := seen[canonicalName]; exists {
			return nil, fmt.Errorf("native runner environment variable %q is duplicated", name)
		}
		seen[canonicalName] = struct{}{}
		if reason, forbidden := forbiddenNativeEnvironment[canonicalName]; forbidden {
			return nil, fmt.Errorf("native runner environment variable %q is forbidden: %s", name, reason)
		}
		if _, reserved := reservedNativeEnvironment[canonicalName]; reserved {
			return nil, fmt.Errorf("native runner environment variable %q is managed by the runner", name)
		}
		if canonicalName == "AGENT_HOST_BEARER_TOKEN_FILE" || canonicalName == "BRIDGE_BEARER_TOKEN_FILE" || canonicalName == "AGENT_HOST_CONNECTOR_TOKEN_FILE" {
			label := "native Bearer token file"
			if canonicalName == "AGENT_HOST_CONNECTOR_TOKEN_FILE" {
				label = "native connector token file"
			}
			value, err = canonicalSecureRegularFile(value, label, true)
			if err != nil {
				return nil, err
			}
		}
		environment = append(environment, canonicalName+"="+value)
	}
	environment = append(environment,
		"AGENT_HOST_INSTANCE_ID="+config.Config.InstanceID,
		"AGENT_HOST_WORKSPACE="+config.Config.Workspace,
		"AGENT_HOST_STATE_FILE="+stateFile,
		"CODEX_HOME="+codexHome,
		"CLAUDE_CONFIG_DIR="+claudeConfig,
	)
	return environment, nil
}

func canonicalNativeSlotDirectory(path, instanceID string) (string, error) {
	resolved, err := canonicalPrivateDirectory(path, "native slot directory")
	if err != nil {
		return "", err
	}
	if filepath.Base(resolved) != instanceID {
		return "", fmt.Errorf("native slot directory basename must match runner instance ID %q", instanceID)
	}
	return resolved, nil
}
