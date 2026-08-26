// agent-hostctl validates and starts one isolated Local Agent Host slot.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

const (
	defaultInstanceID       = "local"
	defaultDockerService    = "agent-host"
	defaultNativeExecutable = "local-agent-host"
)

var errUsage = errors.New("invalid command usage")

type dependencies struct {
	executor         runner.Executor
	stdout           io.Writer
	stderr           io.Writer
	workingDirectory func() (string, error)
	lookupEnv        func(string) (string, bool)
	pollInterval     time.Duration
	stopTimeout      time.Duration
}

type options struct {
	mode             string
	instanceID       string
	workspace        string
	slotDirectory    string
	nativeExecutable string
	dockerExecutable string
	composeFile      string
	composeOverride  string
	environmentFile  string
	service          string
	dockerStop       time.Duration
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	deps := productionDependencies()
	if err := execute(ctx, os.Args[1:], deps); err != nil {
		fmt.Fprintln(deps.stderr, err)
		if errors.Is(err, errUsage) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func productionDependencies() dependencies {
	return dependencies{
		executor:         runner.NewOSExecutor(),
		stdout:           os.Stdout,
		stderr:           os.Stderr,
		workingDirectory: os.Getwd,
		lookupEnv:        os.LookupEnv,
		pollInterval:     250 * time.Millisecond,
		stopTimeout:      15 * time.Second,
	}
}

func execute(ctx context.Context, arguments []string, deps dependencies) error {
	if err := validateDependencies(deps); err != nil {
		return err
	}
	if len(arguments) == 0 {
		printUsage(deps.stderr)
		return errUsage
	}

	switch arguments[0] {
	case "doctor":
		configured, help, err := parseOptions(arguments[0], arguments[1:], deps)
		if err != nil || help {
			return err
		}
		managed, err := buildRunner(configured, deps)
		if err != nil {
			return err
		}
		return doctor(ctx, managed, deps.stdout)
	case "run":
		configured, help, err := parseOptions(arguments[0], arguments[1:], deps)
		if err != nil || help {
			return err
		}
		managed, err := buildRunner(configured, deps)
		if err != nil {
			return err
		}
		return run(ctx, managed, deps)
	case "help", "-h", "--help":
		printUsage(deps.stdout)
		return nil
	default:
		printUsage(deps.stderr)
		return fmt.Errorf("%w: unknown command %q", errUsage, arguments[0])
	}
}

func validateDependencies(deps dependencies) error {
	if deps.executor == nil || deps.stdout == nil || deps.stderr == nil || deps.workingDirectory == nil || deps.lookupEnv == nil {
		return fmt.Errorf("agent-hostctl dependencies are incomplete")
	}
	if deps.pollInterval <= 0 || deps.stopTimeout <= 0 {
		return fmt.Errorf("agent-hostctl lifecycle timeouts must be positive")
	}
	return nil
}

func parseOptions(command string, arguments []string, deps dependencies) (options, bool, error) {
	workingDirectory, err := deps.workingDirectory()
	if err != nil {
		return options{}, false, fmt.Errorf("resolve current directory: %w", err)
	}
	workingDirectory, err = filepath.Abs(workingDirectory)
	if err != nil {
		return options{}, false, fmt.Errorf("resolve absolute current directory: %w", err)
	}

	configured := options{}
	flags := flag.NewFlagSet("agent-hostctl "+command, flag.ContinueOnError)
	flags.SetOutput(deps.stderr)
	flags.StringVar(&configured.mode, "mode", string(runner.ModeNative), "runner mode: native or docker")
	flags.StringVar(&configured.instanceID, "instance-id", defaultInstanceID, "stable stateful slot ID")
	flags.StringVar(&configured.workspace, "workspace", workingDirectory, "absolute dedicated workspace path")
	flags.StringVar(&configured.slotDirectory, "slot-directory", "", "absolute owner-private native state and client-auth directory")
	flags.StringVar(&configured.nativeExecutable, "native-executable", defaultNativeExecutable, "native Local Agent Host executable")
	flags.StringVar(&configured.dockerExecutable, "docker-executable", "docker", "Docker CLI executable")
	flags.StringVar(&configured.composeFile, "compose-file", filepath.Join(workingDirectory, "compose.yaml"), "absolute Docker Compose file path")
	flags.StringVar(&configured.composeOverride, "compose-override", "", "optional absolute Docker Compose override file path")
	flags.StringVar(&configured.environmentFile, "env-file", "", "absolute owner-only Docker Compose environment file")
	flags.StringVar(&configured.service, "service", defaultDockerService, "Docker Compose service name")
	flags.DurationVar(&configured.dockerStop, "docker-stop-timeout", 45*time.Second, "Docker Compose stop timeout")
	flags.Usage = func() { printCommandUsage(flags, command) }

	if err := flags.Parse(arguments); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return options{}, true, nil
		}
		return options{}, false, fmt.Errorf("%w: %v", errUsage, err)
	}
	if flags.NArg() != 0 {
		return options{}, false, fmt.Errorf("%w: unexpected positional arguments", errUsage)
	}
	return configured, false, nil
}

func buildRunner(configured options, deps dependencies) (runner.Runner, error) {
	mode := runner.Mode(strings.ToLower(strings.TrimSpace(configured.mode)))
	logical := runner.LogicalConfig{
		Mode:       mode,
		InstanceID: configured.instanceID,
		Workspace:  configured.workspace,
	}

	switch mode {
	case runner.ModeNative:
		return runner.NewNativeRunner(runner.NativeConfig{
			Config:        logical,
			Executable:    configured.nativeExecutable,
			Environment:   nativeEnvironment(deps.lookupEnv),
			SlotDirectory: configured.slotDirectory,
		}, deps.executor), nil
	case runner.ModeDocker:
		return runner.NewDockerRunner(runner.DockerConfig{
			Config:           logical,
			DockerExecutable: configured.dockerExecutable,
			ComposeFile:      configured.composeFile,
			ComposeOverride:  configured.composeOverride,
			EnvironmentFile:  configured.environmentFile,
			Service:          configured.service,
			StopTimeout:      configured.dockerStop,
		}, deps.executor), nil
	default:
		return nil, fmt.Errorf("%w: mode must be %q or %q", errUsage, runner.ModeNative, runner.ModeDocker)
	}
}

func doctor(ctx context.Context, managed runner.Runner, output io.Writer) error {
	if err := managed.Validate(ctx); err != nil {
		return fmt.Errorf("runner validation failed: %w", err)
	}
	status, err := managed.Status(ctx)
	if err != nil {
		return fmt.Errorf("inspect runner status: %w", err)
	}
	logical := managed.LogicalConfig()
	fmt.Fprintf(output, "runner valid: mode=%s instance=%s state=%s\n", logical.Mode, logical.InstanceID, status.State)
	fmt.Fprintln(output, "execution profiles: advertised and validated by each runtime Agent Card")
	return nil
}

func run(ctx context.Context, managed runner.Runner, deps dependencies) error {
	if err := managed.Start(ctx); err != nil {
		return fmt.Errorf("start runner: %w", err)
	}

	logical := managed.LogicalConfig()
	if logical.Mode == runner.ModeDocker {
		status, err := managed.Status(ctx)
		if err != nil {
			return fmt.Errorf("inspect Docker runner after start: %w", err)
		}
		if status.State != runner.StateRunning {
			return fmt.Errorf("Docker runner did not reach running state: %s", status.State)
		}
		fmt.Fprintf(deps.stdout, "runner started detached: mode=%s instance=%s state=%s\n", logical.Mode, logical.InstanceID, status.State)
		return nil
	}

	fmt.Fprintf(deps.stdout, "runner started attached: mode=%s instance=%s\n", logical.Mode, logical.InstanceID)
	ticker := time.NewTicker(deps.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			stopCtx, cancel := context.WithTimeout(context.Background(), deps.stopTimeout)
			err := managed.Stop(stopCtx)
			cancel()
			if err != nil {
				return fmt.Errorf("stop native runner: %w", err)
			}
			fmt.Fprintf(deps.stdout, "runner stopped: mode=%s instance=%s\n", logical.Mode, logical.InstanceID)
			return nil
		case <-ticker.C:
			status, err := managed.Status(context.Background())
			if err != nil {
				return fmt.Errorf("inspect native runner: %w", err)
			}
			switch status.State {
			case runner.StateStarting, runner.StateRunning, runner.StateStopping:
				continue
			case runner.StateStopped:
				fmt.Fprintf(deps.stdout, "runner stopped: mode=%s instance=%s\n", logical.Mode, logical.InstanceID)
				return nil
			case runner.StateFailed:
				return fmt.Errorf("native runner exited unsuccessfully")
			default:
				return fmt.Errorf("native runner reported unknown state %q", status.State)
			}
		}
	}
}

// nativeEnvironment deliberately copies only non-secret process and host
// configuration. Raw Agent Host tokens and provider credentials are not read.
func nativeEnvironment(lookup func(string) (string, bool)) []string {
	names := []string{
		"HOME", "PATH", "USER", "LOGNAME", "SHELL",
		"TMPDIR", "TMP", "TEMP", "LANG", "LC_ALL", "TZ",
		"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
		"AGENT_HOST_LISTEN", "AGENT_HOST_PUBLIC_BASE_URL",
		"AGENT_HOST_BEARER_TOKEN_FILE", "AGENT_HOST_TURN_TIMEOUT",
		"AGENT_HOST_CONNECTOR_CLUSTER_ID", "AGENT_HOST_CONNECTOR_CONTROL_PLANE_URL",
		"AGENT_HOST_CONNECTOR_ENDPOINT", "AGENT_HOST_CONNECTOR_DEVICE_ID",
		"AGENT_HOST_CONNECTOR_SLOT_ID", "AGENT_HOST_CONNECTOR_MAX_CONCURRENCY",
		"AGENT_HOST_CONNECTOR_TOKEN_FILE",
		"BRIDGE_LISTEN", "BRIDGE_PUBLIC_BASE_URL",
		"BRIDGE_BEARER_TOKEN_FILE", "BRIDGE_TURN_TIMEOUT",
		"CODEX_BIN", "CODEX_SANDBOX", "CODEX_ALLOWED_MODELS",
		"CLAUDE_BIN", "CLAUDE_PERMISSION_MODE", "CLAUDE_ALLOWED_MODELS",
		"DISABLE_AUTOUPDATER",
	}
	environment := make([]string, 0, len(names))
	for _, name := range names {
		if value, ok := lookup(name); ok {
			environment = append(environment, name+"="+value)
		}
	}
	return environment
}

func printUsage(output io.Writer) {
	fmt.Fprintln(output, "Usage: agent-hostctl <doctor|run> [flags]")
	fmt.Fprintln(output, "Run agent-hostctl <command> --help for command flags.")
}

func printCommandUsage(flags *flag.FlagSet, command string) {
	fmt.Fprintf(flags.Output(), "Usage: agent-hostctl %s [flags]\n", command)
	flags.PrintDefaults()
}
