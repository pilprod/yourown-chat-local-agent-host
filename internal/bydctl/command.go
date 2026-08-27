// Package bydctl implements the local-owner (BYD) runner command surface.
// It is shared by the legacy agent-hostctl binary and client-local byd so the
// compatibility entrypoint and the new authority-oriented CLI cannot drift.
package bydctl

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

const (
	defaultInstanceID       = "local"
	defaultDockerService    = "agent-host"
	defaultNativeExecutable = "local-agent-host"
)

// ErrUsage marks a command-line usage error. Entrypoints should return exit
// code 2 for errors wrapping ErrUsage.
var ErrUsage = errors.New("invalid command usage")

// Surface describes only presentation differences between compatibility and
// authority-oriented entrypoints. Runner behavior is otherwise identical.
type Surface struct {
	Program        string
	LauncherFlag   string
	LauncherLabel  string
	DependencyName string
}

// LegacySurface preserves agent-hostctl output and its historical --mode flag.
func LegacySurface() Surface {
	return Surface{
		Program:        "agent-hostctl",
		LauncherFlag:   "mode",
		LauncherLabel:  "mode",
		DependencyName: "agent-hostctl",
	}
}

// ClientLocalSurface is the BYD authority surface. Launcher selection remains
// orthogonal to authority and is therefore exposed as --launcher.
func ClientLocalSurface() Surface {
	return Surface{
		Program:        "client-local byd",
		LauncherFlag:   "launcher",
		LauncherLabel:  "launcher",
		DependencyName: "client-local byd",
	}
}

// Dependencies makes process and environment effects injectable for tests.
type Dependencies struct {
	Executor         runner.Executor
	Stdout           io.Writer
	Stderr           io.Writer
	WorkingDirectory func() (string, error)
	LookupEnv        func(string) (string, bool)
	PollInterval     time.Duration
	StopTimeout      time.Duration
}

type options struct {
	launcher         string
	instanceID       string
	workspace        string
	slotDirectory    string
	nativeExecutable string
	dockerExecutable string
	composeFile      string
	environmentFile  string
	service          string
	dockerStop       time.Duration
}

// Execute handles doctor and run for one locally owned slot.
func Execute(ctx context.Context, arguments []string, deps Dependencies, surface Surface) error {
	if err := validateSurface(surface); err != nil {
		return err
	}
	if err := validateDependencies(deps, surface); err != nil {
		return err
	}
	if len(arguments) == 0 {
		printUsage(deps.Stderr, surface)
		return ErrUsage
	}

	switch arguments[0] {
	case "doctor":
		configured, help, err := parseOptions(arguments[0], arguments[1:], deps, surface)
		if err != nil || help {
			return err
		}
		managed, err := buildRunner(configured, deps, surface)
		if err != nil {
			return err
		}
		return doctor(ctx, managed, deps.Stdout, surface)
	case "run":
		configured, help, err := parseOptions(arguments[0], arguments[1:], deps, surface)
		if err != nil || help {
			return err
		}
		managed, err := buildRunner(configured, deps, surface)
		if err != nil {
			return err
		}
		return run(ctx, managed, deps, surface)
	case "help", "-h", "--help":
		printUsage(deps.Stdout, surface)
		return nil
	default:
		printUsage(deps.Stderr, surface)
		return fmt.Errorf("%w: unknown command %q", ErrUsage, arguments[0])
	}
}

func validateSurface(surface Surface) error {
	if strings.TrimSpace(surface.Program) == "" || strings.TrimSpace(surface.LauncherFlag) == "" ||
		strings.TrimSpace(surface.LauncherLabel) == "" || strings.TrimSpace(surface.DependencyName) == "" {
		return fmt.Errorf("BYD command surface is incomplete")
	}
	return nil
}

func validateDependencies(deps Dependencies, surface Surface) error {
	if deps.Executor == nil || deps.Stdout == nil || deps.Stderr == nil || deps.WorkingDirectory == nil || deps.LookupEnv == nil {
		return fmt.Errorf("%s dependencies are incomplete", surface.DependencyName)
	}
	if deps.PollInterval <= 0 || deps.StopTimeout <= 0 {
		return fmt.Errorf("%s lifecycle timeouts must be positive", surface.DependencyName)
	}
	return nil
}

func parseOptions(command string, arguments []string, deps Dependencies, surface Surface) (options, bool, error) {
	workingDirectory, err := deps.WorkingDirectory()
	if err != nil {
		return options{}, false, fmt.Errorf("resolve current directory: %w", err)
	}
	workingDirectory, err = filepath.Abs(workingDirectory)
	if err != nil {
		return options{}, false, fmt.Errorf("resolve absolute current directory: %w", err)
	}

	configured := options{}
	flags := flag.NewFlagSet(surface.Program+" "+command, flag.ContinueOnError)
	flags.SetOutput(deps.Stderr)
	flags.StringVar(&configured.launcher, surface.LauncherFlag, string(runner.ModeNative), "runner "+surface.LauncherLabel+": native or docker")
	flags.StringVar(&configured.instanceID, "instance-id", defaultInstanceID, "stable stateful slot ID")
	flags.StringVar(&configured.workspace, "workspace", workingDirectory, "absolute dedicated workspace path")
	flags.StringVar(&configured.slotDirectory, "slot-directory", "", "absolute owner-private native state and client-auth directory")
	flags.StringVar(&configured.nativeExecutable, "native-executable", defaultNativeExecutable, "native Local Agent Host executable")
	flags.StringVar(&configured.dockerExecutable, "docker-executable", "docker", "Docker CLI executable")
	flags.StringVar(&configured.composeFile, "compose-file", filepath.Join(workingDirectory, "compose.yaml"), "absolute Docker Compose file path")
	flags.StringVar(&configured.environmentFile, "env-file", "", "absolute owner-only Docker Compose environment file")
	flags.StringVar(&configured.service, "service", defaultDockerService, "Docker Compose service name")
	flags.DurationVar(&configured.dockerStop, "docker-stop-timeout", 45*time.Second, "Docker Compose stop timeout")
	flags.Usage = func() { printCommandUsage(flags, command, surface) }

	if err := flags.Parse(arguments); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return options{}, true, nil
		}
		return options{}, false, fmt.Errorf("%w: %v", ErrUsage, err)
	}
	if flags.NArg() != 0 {
		return options{}, false, fmt.Errorf("%w: unexpected positional arguments", ErrUsage)
	}
	return configured, false, nil
}

func buildRunner(configured options, deps Dependencies, surface Surface) (runner.Runner, error) {
	launcher := runner.Mode(strings.ToLower(strings.TrimSpace(configured.launcher)))
	logical := runner.LogicalConfig{
		Mode:       launcher,
		InstanceID: configured.instanceID,
		Workspace:  configured.workspace,
	}

	switch launcher {
	case runner.ModeNative:
		return runner.NewNativeRunner(runner.NativeConfig{
			Config:        logical,
			Executable:    configured.nativeExecutable,
			Environment:   nativeEnvironment(deps.LookupEnv),
			SlotDirectory: configured.slotDirectory,
		}, deps.Executor), nil
	case runner.ModeDocker:
		return runner.NewDockerRunner(runner.DockerConfig{
			Config:           logical,
			DockerExecutable: configured.dockerExecutable,
			ComposeFile:      configured.composeFile,
			EnvironmentFile:  configured.environmentFile,
			Service:          configured.service,
			StopTimeout:      configured.dockerStop,
		}, deps.Executor), nil
	default:
		return nil, fmt.Errorf("%w: %s must be %q or %q", ErrUsage, surface.LauncherLabel, runner.ModeNative, runner.ModeDocker)
	}
}

func doctor(ctx context.Context, managed runner.Runner, output io.Writer, surface Surface) error {
	if err := managed.Validate(ctx); err != nil {
		return fmt.Errorf("runner validation failed: %w", err)
	}
	status, err := managed.Status(ctx)
	if err != nil {
		return fmt.Errorf("inspect runner status: %w", err)
	}
	logical := managed.LogicalConfig()
	fmt.Fprintf(output, "runner valid: %s=%s instance=%s state=%s\n", surface.LauncherLabel, logical.Mode, logical.InstanceID, status.State)
	fmt.Fprintln(output, "execution profiles: advertised and validated by each runtime Agent Card")
	return nil
}

func run(ctx context.Context, managed runner.Runner, deps Dependencies, surface Surface) error {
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
		fmt.Fprintf(deps.Stdout, "runner started detached: %s=%s instance=%s state=%s\n", surface.LauncherLabel, logical.Mode, logical.InstanceID, status.State)
		return nil
	}

	fmt.Fprintf(deps.Stdout, "runner started attached: %s=%s instance=%s\n", surface.LauncherLabel, logical.Mode, logical.InstanceID)
	ticker := time.NewTicker(deps.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			stopCtx, cancel := context.WithTimeout(context.Background(), deps.StopTimeout)
			err := managed.Stop(stopCtx)
			cancel()
			if err != nil {
				return fmt.Errorf("stop native runner: %w", err)
			}
			fmt.Fprintf(deps.Stdout, "runner stopped: %s=%s instance=%s\n", surface.LauncherLabel, logical.Mode, logical.InstanceID)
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
				fmt.Fprintf(deps.Stdout, "runner stopped: %s=%s instance=%s\n", surface.LauncherLabel, logical.Mode, logical.InstanceID)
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

func printUsage(output io.Writer, surface Surface) {
	fmt.Fprintf(output, "Usage: %s <doctor|run> [flags]\n", surface.Program)
	fmt.Fprintf(output, "Run %s <command> --help for command flags.\n", surface.Program)
}

func printCommandUsage(flags *flag.FlagSet, command string, surface Surface) {
	fmt.Fprintf(flags.Output(), "Usage: %s %s [flags]\n", surface.Program, command)
	flags.PrintDefaults()
}
