// Package managedruntimeapp runs the private child runtime launched by one
// managed ExternalSlot controller. It is not a public network service.
package managedruntimeapp

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/bridge"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimeinput"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedtransport"
)

var ErrUsage = errors.New("managed runtime command usage error")

const (
	readinessTokenEnvironment = "YOUROWN_CHAT_READINESS_TOKEN"
	activationEnvironment     = "YOUROWN_CHAT_MANAGED_ACTIVATION"
	configEnvironment         = "KAGENT_CONFIG_JSON"
	agentCardEnvironment      = "KAGENT_AGENT_CARD_JSON"
)

var activationPattern = regexp.MustCompile(`^sha256:([0-9a-f]{64})$`)

// Execute starts one private A2A child runtime from the credential-free
// declarative environment supplied by the local slot controller.
func Execute(ctx context.Context, arguments []string, stdout, stderr io.Writer) error {
	if ctx == nil || stdout == nil || stderr == nil {
		return fmt.Errorf("managed runtime dependencies are incomplete")
	}
	if len(arguments) == 0 || arguments[0] != "serve" {
		printUsage(stderr)
		return ErrUsage
	}
	flags := flag.NewFlagSet("client-local managed runtime serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	listenAddress := ""
	container := false
	flags.StringVar(&listenAddress, "listen", "", "private runtime listen address")
	flags.BoolVar(&container, "container", false, "bind the fixed managed container endpoint")
	flags.Usage = func() { printUsage(flags.Output()) }
	if err := flags.Parse(arguments[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return fmt.Errorf("%w: %v", ErrUsage, err)
	}
	if flags.NArg() != 0 || listenAddress == "" {
		return fmt.Errorf("%w: --listen is required and positional arguments are not accepted", ErrUsage)
	}
	if err := validateListenAddress(listenAddress, container); err != nil {
		return fmt.Errorf("%w: %v", ErrUsage, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	workspace, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve managed runtime workspace: %w", err)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("resolve managed runtime state directory: %w", err)
	}
	configJSON, agentCardJSON, activation, readinessToken, err := loadLaunchInput(
		container, managedruntimeinput.ContainerDirectory, managedruntimeinput.ContainerSecretDirectory,
	)
	if err != nil {
		return err
	}
	stateFile, err := managedStateFile(cache, activation)
	if err != nil {
		return err
	}
	configured, err := bridge.DecodeManagedRuntimeConfig(
		configJSON, agentCardJSON, workspace, stateFile,
	)
	if err != nil {
		return err
	}
	configured.CodexBinary = os.Getenv("CODEX_BIN")
	configured.ClaudeBinary = os.Getenv("CLAUDE_BIN")
	configured.CodexSandbox = managedDefault(os.Getenv("CODEX_SANDBOX"), "workspace-write")
	configured.ClaudePermissionMode = managedDefault(os.Getenv("CLAUDE_PERMISSION_MODE"), "dontAsk")
	configured.ReadinessToken = readinessToken
	configured.Activation = activation
	runtime, err := bridge.NewManagedRuntimeServer(configured)
	if err != nil {
		return fmt.Errorf("construct managed A2A runtime: %w", err)
	}
	defer runtime.Stop()

	listener, err := net.Listen("tcp", listenAddress)
	if err != nil {
		return fmt.Errorf("listen for managed A2A runtime: %w", err)
	}
	defer listener.Close()
	authenticatedListener, err := managedtransport.WrapListener(listener, configured.ReadinessToken)
	if err != nil {
		return fmt.Errorf("protect managed A2A runtime listener: %w", err)
	}
	httpServer := &http.Server{
		Handler: runtime.Handler(), ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20,
	}
	serveResult := make(chan error, 1)
	go func() { serveResult <- httpServer.Serve(authenticatedListener) }()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shut down managed A2A runtime: %w", err)
		}
		return ctx.Err()
	case err := <-serveResult:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve managed A2A runtime: %w", err)
	}
}

func loadLaunchInput(container bool, containerDirectory, containerSecretDirectory string) ([]byte, []byte, string, string, error) {
	if !container {
		return []byte(os.Getenv(configEnvironment)), []byte(os.Getenv(agentCardEnvironment)),
			os.Getenv(activationEnvironment), os.Getenv(readinessTokenEnvironment), nil
	}
	for _, name := range []string{configEnvironment, agentCardEnvironment, activationEnvironment, readinessTokenEnvironment} {
		if _, present := os.LookupEnv(name); present {
			return nil, nil, "", "", fmt.Errorf("managed container runtime rejects declarative environment input")
		}
	}
	input, err := managedruntimeinput.ConsumeDirectories(containerDirectory, containerSecretDirectory)
	if err != nil {
		return nil, nil, "", "", err
	}
	return input.ConfigJSON, input.AgentCardJSON, input.Activation, input.TransportToken, nil
}

func managedStateFile(cache, activation string) (string, error) {
	matches := activationPattern.FindStringSubmatch(activation)
	if len(matches) != 2 {
		return "", fmt.Errorf("managed runtime activation identity is invalid")
	}
	return filepath.Join(cache, "yourown-chat-local-agent-host", "managed-sessions", matches[1]+".json"), nil
}

func validateListenAddress(address string, container bool) error {
	if strings.TrimSpace(address) != address {
		return fmt.Errorf("managed runtime listen address is invalid")
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || port == "" {
		return fmt.Errorf("managed runtime listen address must be host:port")
	}
	if container {
		if address != "0.0.0.0:8081" {
			return fmt.Errorf("managed container runtime must listen on 0.0.0.0:8081")
		}
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("native managed runtime must use an explicit loopback IP")
	}
	parsed, err := net.LookupPort("tcp", port)
	if err != nil || parsed == 0 {
		return fmt.Errorf("managed runtime listen port is invalid")
	}
	return nil
}

func managedDefault(value, fallback string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return fallback
}

func printUsage(output io.Writer) {
	fmt.Fprintln(output, "Usage: client-local managed runtime serve --listen <loopback-ip:port> [--container]")
}
