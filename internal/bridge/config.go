package bridge

import (
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ListenAddress               string
	PublicBaseURL               string
	BearerToken                 string
	InstanceID                  string
	Workspace                   string
	StateFile                   string
	TurnTimeout                 time.Duration
	CodexBinary                 string
	CodexSandbox                string
	CodexAllowedModels          []string
	managedCodexFileCredentials bool
	ClaudeBinary                string
	ClaudePermissionMode        string
	ClaudeAllowedModels         []string
}

func LoadConfig() (Config, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return Config{}, fmt.Errorf("resolve current directory: %w", err)
	}
	workspace, err := resolveWorkspace(envOrAlias("AGENT_HOST_WORKSPACE", "BRIDGE_WORKSPACE", cwd))
	if err != nil {
		return Config{}, err
	}

	stateFile := rawEnvAlias("AGENT_HOST_STATE_FILE", "BRIDGE_STATE_FILE")
	if stateFile == "" {
		cacheDir, cacheErr := os.UserCacheDir()
		if cacheErr != nil {
			return Config{}, fmt.Errorf("resolve user cache directory: %w", cacheErr)
		}
		stateFile = defaultStateFile(cacheDir)
	}

	timeout, err := time.ParseDuration(envOrAlias("AGENT_HOST_TURN_TIMEOUT", "BRIDGE_TURN_TIMEOUT", "30m"))
	if err != nil || timeout <= 0 {
		return Config{}, fmt.Errorf("AGENT_HOST_TURN_TIMEOUT must be a positive Go duration")
	}

	token, err := loadBearerToken()
	if err != nil {
		return Config{}, err
	}
	listen := envOrAlias("AGENT_HOST_LISTEN", "BRIDGE_LISTEN", "127.0.0.1:8787")
	if err := validateListener(listen, token); err != nil {
		return Config{}, err
	}

	publicURL := strings.TrimRight(envOrAlias("AGENT_HOST_PUBLIC_BASE_URL", "BRIDGE_PUBLIC_BASE_URL", "http://"+listen), "/")
	if err := validatePublicEndpoint(publicURL, token); err != nil {
		return Config{}, err
	}
	instanceID := envOr("AGENT_HOST_INSTANCE_ID", "local")
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`).MatchString(instanceID) {
		return Config{}, fmt.Errorf("AGENT_HOST_INSTANCE_ID must be 1-63 letters, digits, dots, underscores, or hyphens")
	}
	codexModels, err := parseModelList(os.Getenv("CODEX_ALLOWED_MODELS"))
	if err != nil {
		return Config{}, fmt.Errorf("CODEX_ALLOWED_MODELS: %w", err)
	}
	claudeModels, err := parseModelList(envOr("CLAUDE_ALLOWED_MODELS", "opus,sonnet,haiku"))
	if err != nil {
		return Config{}, fmt.Errorf("CLAUDE_ALLOWED_MODELS: %w", err)
	}

	return Config{
		ListenAddress:        listen,
		PublicBaseURL:        publicURL,
		BearerToken:          token,
		InstanceID:           instanceID,
		Workspace:            workspace,
		StateFile:            stateFile,
		TurnTimeout:          timeout,
		CodexBinary:          os.Getenv("CODEX_BIN"),
		CodexSandbox:         envOr("CODEX_SANDBOX", "workspace-write"),
		CodexAllowedModels:   codexModels,
		ClaudeBinary:         os.Getenv("CLAUDE_BIN"),
		ClaudePermissionMode: envOr("CLAUDE_PERMISSION_MODE", "dontAsk"),
		ClaudeAllowedModels:  claudeModels,
	}, nil
}

func resolveWorkspace(workspace string) (string, error) {
	absolute, err := filepath.Abs(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve AGENT_HOST_WORKSPACE: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", fmt.Errorf("resolve AGENT_HOST_WORKSPACE: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("inspect AGENT_HOST_WORKSPACE: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("AGENT_HOST_WORKSPACE must be an existing directory")
	}
	return filepath.Clean(resolved), nil
}

func validateListener(address, token string) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("AGENT_HOST_LISTEN must be host:port: %w", err)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return fmt.Errorf("AGENT_HOST_LISTEN contains an invalid port")
	}
	ip := net.ParseIP(host)
	isLoopback := host == "localhost" || (ip != nil && ip.IsLoopback())
	if !isLoopback && token == "" {
		return fmt.Errorf("AGENT_HOST_BEARER_TOKEN is required when AGENT_HOST_LISTEN is not loopback")
	}
	return nil
}

func validatePublicEndpoint(rawURL, token string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("AGENT_HOST_PUBLIC_BASE_URL must be an absolute HTTP or HTTPS URL")
	}
	host := parsed.Hostname()
	ip := net.ParseIP(host)
	isLoopback := host == "localhost" || (ip != nil && ip.IsLoopback())
	if !isLoopback && parsed.Scheme != "https" {
		return fmt.Errorf("AGENT_HOST_PUBLIC_BASE_URL must use HTTPS for a non-loopback host")
	}
	if !isLoopback && token == "" {
		return fmt.Errorf("AGENT_HOST_BEARER_TOKEN is required for a non-loopback public URL")
	}
	if token != "" && len(token) < 32 {
		return fmt.Errorf("AGENT_HOST_BEARER_TOKEN must contain at least 32 bytes")
	}
	return nil
}

func defaultStateFile(cacheDir string) string {
	current := filepath.Join(cacheDir, "yourown-chat-local-agent-host", "sessions.json")
	legacy := filepath.Join(cacheDir, "yourown-chat-client-bridge", "sessions.json")
	if _, err := os.Stat(current); err == nil {
		return current
	}
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return current
}

func rawEnvAlias(primary, legacy string) string {
	if value, ok := os.LookupEnv(primary); ok {
		return value
	}
	return os.Getenv(legacy)
}

func envOrAlias(primary, legacy, fallback string) string {
	if value, ok := os.LookupEnv(primary); ok {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
		return fallback
	}
	if value := strings.TrimSpace(os.Getenv(legacy)); value != "" {
		return value
	}
	return fallback
}

func envOr(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func parseModelList(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	seen := map[string]struct{}{}
	var models []string
	for _, item := range strings.Split(raw, ",") {
		model := strings.TrimSpace(item)
		if !modelIDPattern.MatchString(model) {
			return nil, fmt.Errorf("invalid model identifier %q", model)
		}
		if _, exists := seen[model]; exists {
			continue
		}
		seen[model] = struct{}{}
		models = append(models, model)
	}
	return models, nil
}

func loadBearerToken() (string, error) {
	token := rawEnvAlias("AGENT_HOST_BEARER_TOKEN", "BRIDGE_BEARER_TOKEN")
	path := strings.TrimSpace(rawEnvAlias("AGENT_HOST_BEARER_TOKEN_FILE", "BRIDGE_BEARER_TOKEN_FILE"))
	if token != "" && path != "" {
		return "", fmt.Errorf("set only one of AGENT_HOST_BEARER_TOKEN and AGENT_HOST_BEARER_TOKEN_FILE")
	}
	if path == "" {
		return token, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read AGENT_HOST_BEARER_TOKEN_FILE: %w", err)
	}
	defer file.Close()
	const maxBearerTokenFileBytes = 64 << 10
	data, err := io.ReadAll(io.LimitReader(file, maxBearerTokenFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("read AGENT_HOST_BEARER_TOKEN_FILE: %w", err)
	}
	if len(data) > maxBearerTokenFileBytes {
		return "", fmt.Errorf("AGENT_HOST_BEARER_TOKEN_FILE exceeds 64 KiB")
	}
	token = strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("AGENT_HOST_BEARER_TOKEN_FILE is empty")
	}
	return token, nil
}
