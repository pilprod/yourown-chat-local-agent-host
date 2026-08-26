package runner

import (
	"context"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	composeServicePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	containerIDPattern    = regexp.MustCompile(`^[a-f0-9]{12,64}$`)
)

var dockerClientEnvironmentAllowlist = []string{
	"HOME", "PATH", "USER", "LOGNAME", "TMPDIR", "TMP", "TEMP",
	"XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"DOCKER_API_VERSION", "DOCKER_CONFIG", "DOCKER_CONTEXT", "DOCKER_DEFAULT_PLATFORM",
	"DOCKER_HOST", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH",
	"DOCKER_CONTENT_TRUST", "DOCKER_CONTENT_TRUST_SERVER", "DOCKER_CUSTOM_HEADERS",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
}

// DockerConfig configures one Docker Compose project and service. The project
// name is always Config.InstanceID. ComposeOverride, when present, follows the
// base ComposeFile. EnvironmentFile is passed to Docker Compose by path and is
// never read by this package.
type DockerConfig struct {
	Config           LogicalConfig
	DockerExecutable string
	ComposeFile      string
	ComposeOverride  string
	EnvironmentFile  string
	Service          string
	StopTimeout      time.Duration
}

// DockerRunner manages one isolated Docker Compose service.
type DockerRunner struct {
	config   DockerConfig
	executor Executor
	mu       sync.Mutex
}

// NewDockerRunner constructs a Docker runner. Validation is explicit through
// Validate and also occurs before lifecycle commands.
func NewDockerRunner(config DockerConfig, executor Executor) *DockerRunner {
	if strings.TrimSpace(config.DockerExecutable) == "" {
		config.DockerExecutable = "docker"
	}
	if config.StopTimeout == 0 {
		config.StopTimeout = 45 * time.Second
	}
	if canonical, err := canonicalLogicalConfig(config.Config, ModeDocker); err == nil {
		config.Config = canonical
	}
	return &DockerRunner{config: config, executor: executor}
}

func (r *DockerRunner) LogicalConfig() LogicalConfig {
	return r.config.Config
}

func (r *DockerRunner) Validate(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.validateCompose(ctx)
}

func (r *DockerRunner) validateCompose(ctx context.Context) error {
	command, err := r.composeCommand(ctx, "config", "--quiet")
	if err != nil {
		return err
	}
	if _, err := r.executor.Run(ctx, command); err != nil {
		return fmt.Errorf("validate Docker Compose configuration: %w", err)
	}
	command, err = r.composeCommand(ctx, "config", "--services")
	if err != nil {
		return err
	}
	result, err := r.executor.Run(ctx, command)
	if err != nil {
		return fmt.Errorf("list Docker Compose services: %w", err)
	}
	for _, service := range strings.Fields(result.Stdout) {
		if service == r.config.Service {
			return nil
		}
	}
	return fmt.Errorf("Docker Compose service %q is not defined", r.config.Service)
}

func (r *DockerRunner) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.validateCompose(ctx); err != nil {
		return err
	}
	command, err := r.composeCommand(ctx, "up", "--detach", "--no-build", "--no-deps", r.config.Service)
	if err != nil {
		return err
	}
	if _, err := r.executor.Run(ctx, command); err != nil {
		return fmt.Errorf("start Docker runner: %w", err)
	}
	return nil
}

func (r *DockerRunner) Stop(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	seconds := int64(math.Ceil(r.config.StopTimeout.Seconds()))
	command, err := r.composeCommand(ctx, "stop", "--timeout", strconv.FormatInt(seconds, 10), r.config.Service)
	if err != nil {
		return err
	}
	if _, err := r.executor.Run(ctx, command); err != nil {
		return fmt.Errorf("stop Docker runner: %w", err)
	}
	return nil
}

func (r *DockerRunner) Status(ctx context.Context) (Status, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	base, err := r.baseCommand(ctx)
	if err != nil {
		return Status{State: StateUnknown}, err
	}
	psCommand := base
	psCommand.Arguments = append(psCommand.Arguments, "ps", "--all", "--quiet", r.config.Service)
	result, err := r.executor.Run(ctx, psCommand)
	if err != nil {
		return Status{State: StateUnknown}, fmt.Errorf("inspect Docker runner: %w", err)
	}
	containerIDs := strings.Fields(result.Stdout)
	if len(containerIDs) == 0 {
		return Status{State: StateStopped}, nil
	}
	for _, containerID := range containerIDs {
		if !containerIDPattern.MatchString(containerID) {
			return Status{State: StateUnknown}, fmt.Errorf("inspect Docker runner: invalid container ID")
		}
	}
	inspectCommand := Command{
		Path:        base.Path,
		Arguments:   append([]string{"inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}"}, containerIDs...),
		Environment: cloneStrings(base.Environment),
	}
	result, err = r.executor.Run(ctx, inspectCommand)
	if err != nil {
		return Status{State: StateUnknown}, fmt.Errorf("inspect Docker runner state: %w", err)
	}
	state, err := parseDockerInspectState(result.Stdout, len(containerIDs))
	if err != nil {
		return Status{State: StateUnknown}, fmt.Errorf("inspect Docker runner state: %w", err)
	}
	return Status{State: state}, nil
}

func parseDockerInspectState(output string, containerCount int) (State, error) {
	fields := strings.Fields(output)
	if len(fields) != containerCount*2 {
		return StateUnknown, fmt.Errorf("unexpected Docker inspect result")
	}
	state := StateStopped
	for index := 0; index < len(fields); index += 2 {
		exitCode, err := strconv.Atoi(fields[index+1])
		if err != nil || exitCode < 0 {
			return StateUnknown, fmt.Errorf("invalid Docker exit code")
		}
		candidate := StateUnknown
		switch fields[index] {
		case "running":
			candidate = StateRunning
		case "created", "restarting":
			candidate = StateStarting
		case "removing":
			candidate = StateStopping
		case "exited":
			if exitCode == 0 {
				candidate = StateStopped
			} else {
				candidate = StateFailed
			}
		case "dead":
			candidate = StateFailed
		case "paused":
			candidate = StateUnknown
		default:
			return StateUnknown, fmt.Errorf("unknown Docker state")
		}
		if dockerStatePriority(candidate) > dockerStatePriority(state) {
			state = candidate
		}
	}
	return state, nil
}

func dockerStatePriority(state State) int {
	switch state {
	case StateFailed:
		return 5
	case StateUnknown:
		return 4
	case StateStopping:
		return 3
	case StateStarting:
		return 2
	case StateRunning:
		return 1
	default:
		return 0
	}
}

func (r *DockerRunner) composeCommand(ctx context.Context, arguments ...string) (Command, error) {
	base, err := r.baseCommand(ctx)
	if err != nil {
		return Command{}, err
	}
	base.Arguments = append(base.Arguments, arguments...)
	return base, nil
}

func (r *DockerRunner) baseCommand(ctx context.Context) (Command, error) {
	if err := ctx.Err(); err != nil {
		return Command{}, err
	}
	logical, err := canonicalLogicalConfig(r.config.Config, ModeDocker)
	if err != nil {
		return Command{}, err
	}
	if r.executor == nil {
		return Command{}, fmt.Errorf("Docker runner executor is required")
	}
	composeFile, err := canonicalSecureRegularFile(r.config.ComposeFile, "Docker Compose file", false)
	if err != nil {
		return Command{}, err
	}
	composeOverride := ""
	if r.config.ComposeOverride != "" {
		composeOverride, err = canonicalSecureRegularFile(r.config.ComposeOverride, "Docker Compose override file", false)
		if err != nil {
			return Command{}, err
		}
	}
	environmentFile := ""
	if r.config.EnvironmentFile != "" {
		environmentFile, err = canonicalSecureRegularFile(r.config.EnvironmentFile, "Docker environment file", true)
		if err != nil {
			return Command{}, err
		}
	}
	if !composeServicePattern.MatchString(r.config.Service) {
		return Command{}, fmt.Errorf("Docker Compose service must match %s", composeServicePattern)
	}
	if r.config.StopTimeout <= 0 {
		return Command{}, fmt.Errorf("Docker stop timeout must be positive")
	}
	executable, err := r.executor.LookPath(r.config.DockerExecutable)
	if err != nil {
		return Command{}, err
	}
	arguments := []string{
		"compose",
		"--project-name", logical.InstanceID,
		"--file", composeFile,
	}
	if composeOverride != "" {
		arguments = append(arguments, "--file", composeOverride)
	}
	if environmentFile != "" {
		arguments = append(arguments, "--env-file", environmentFile)
	}
	return Command{
		Path:        executable,
		Arguments:   arguments,
		Environment: dockerCommandEnvironment(logical),
	}, nil
}

func dockerCommandEnvironment(config LogicalConfig) []string {
	environment := make([]string, 0, len(dockerClientEnvironmentAllowlist)+3)
	for _, name := range dockerClientEnvironmentAllowlist {
		if value, ok := os.LookupEnv(name); ok {
			environment = append(environment, name+"="+value)
		}
	}
	return append(environment,
		"AGENT_HOST_INSTANCE_ID="+config.InstanceID,
		"AGENT_HOST_WORKSPACE="+config.Workspace,
		"AGENT_WORKSPACE="+config.Workspace,
	)
}
