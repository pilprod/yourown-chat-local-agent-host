package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type codexAdapter struct {
	binary                 string
	workspace              string
	sandbox                string
	developerInstruction   string
	catalog                executionCatalog
	managedFileCredentials bool
}

func newCodexAdapter(cfg Config) (*codexAdapter, error) {
	binary, err := discoverCodex(cfg.CodexBinary)
	if err != nil {
		return nil, err
	}
	adapter := &codexAdapter{
		binary: binary, workspace: cfg.Workspace, sandbox: cfg.CodexSandbox,
		managedFileCredentials: cfg.managedCodexFileCredentials,
	}
	adapter.catalog = loadCodexCatalog(binary, cfg.Workspace, cfg.CodexAllowedModels)
	return adapter, nil
}

func (a *codexAdapter) Run(ctx context.Context, previousSessionID, prompt string, options executionOptions) (string, string, error) {
	output, err := os.CreateTemp("", "local-agent-host-codex-*.txt")
	if err != nil {
		return "", "", fmt.Errorf("create Codex output file: %w", err)
	}
	outputPath := output.Name()
	if err := output.Close(); err != nil {
		return "", "", fmt.Errorf("close Codex output file: %w", err)
	}
	defer os.Remove(outputPath)

	args := a.args(previousSessionID, outputPath, options)
	result, err := runProcess(ctx, a.binary, args, a.workspace, prompt)
	sessionID := previousSessionID
	var parseErr error
	if sessionID == "" {
		sessionID, parseErr = parseCodexSessionID(result.Stdout)
	}
	if err != nil {
		return "", sessionID, err
	}

	if parseErr != nil && sessionID == "" {
		return "", "", parseErr
	}
	answer, err := readFileLimited(outputPath, maxResponseBytes)
	if err != nil {
		return "", sessionID, fmt.Errorf("read Codex final response: %w", err)
	}
	if strings.TrimSpace(string(answer)) == "" {
		return "", sessionID, fmt.Errorf("Codex returned an empty final response")
	}
	return strings.TrimSpace(string(answer)), sessionID, nil
}

func readFileLimited(path string, limit int) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return data, nil
}

func (a *codexAdapter) args(previousSessionID, outputPath string, options executionOptions) []string {
	if previousSessionID != "" {
		args := appendManagedCodexCredentialStore([]string{"exec", "resume"}, a.managedFileCredentials)
		args = appendCodexExecutionOptions(args, options)
		args = appendCodexDeveloperInstruction(args, a.developerInstruction)
		if a.sandbox == "danger-full-access" {
			args = append(args, "--dangerously-bypass-approvals-and-sandbox")
		}
		return append(args, "--json", "--output-last-message", outputPath, previousSessionID, "-")
	}

	args := appendManagedCodexCredentialStore([]string{"exec"}, a.managedFileCredentials)
	args = appendCodexExecutionOptions(args, options)
	args = appendCodexDeveloperInstruction(args, a.developerInstruction)
	args = append(args, "--json", "--color", "never")
	switch a.sandbox {
	case "workspace-write":
		// --approve-for-me already selects the workspace-write sandbox and is
		// mutually exclusive with an explicit --sandbox in current Codex CLI.
		args = append(args, "--approve-for-me")
	case "danger-full-access":
		// This mode is for a container or VM that already provides the
		// filesystem/process boundary. It also disables interactive approvals,
		// which cannot be completed through the A2A execution path.
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	default:
		args = append(args, "--sandbox", a.sandbox)
	}
	return append(args, "--output-last-message", outputPath, "-")
}

func appendManagedCodexCredentialStore(args []string, enabled bool) []string {
	if !enabled {
		return args
	}
	return append(args, "--config", `cli_auth_credentials_store="file"`)
}

func appendCodexDeveloperInstruction(args []string, instruction string) []string {
	if strings.TrimSpace(instruction) == "" {
		return args
	}
	encoded, err := json.Marshal(instruction)
	if err != nil {
		panic(err)
	}
	return append(args, "--config", "developer_instructions="+string(encoded))
}

func appendCodexExecutionOptions(args []string, options executionOptions) []string {
	if options.Model != "" {
		args = append(args, "--model", options.Model)
	}
	if options.Effort != "" {
		args = append(args, "--config", fmt.Sprintf("model_reasoning_effort=%q", options.Effort))
	}
	switch options.Speed {
	case "standard":
		args = append(args, "--config", `service_tier="default"`, "--disable", "fast_mode")
	case "fast":
		args = append(args, "--config", `service_tier="fast"`, "--enable", "fast_mode")
	}
	return args
}

func (a *codexAdapter) ExecutionCatalog() executionCatalog {
	return a.catalog
}

func loadCodexCatalog(binary, workspace string, allowed []string) executionCatalog {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := runProcess(ctx, binary, []string{"debug", "models", "--bundled"}, workspace, "")
	if err != nil {
		return filterCatalog(executionCatalog{}, allowed,
			[]string{"low", "medium", "high", "xhigh", "max", "ultra"},
			[]string{"standard"})
	}
	var document struct {
		Models []struct {
			Slug                     string `json:"slug"`
			Visibility               string `json:"visibility"`
			SupportedReasoningLevels []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
			AdditionalSpeedTiers []string `json:"additional_speed_tiers"`
		} `json:"models"`
	}
	if err := json.Unmarshal(result.Stdout, &document); err != nil {
		return filterCatalog(executionCatalog{}, allowed,
			[]string{"low", "medium", "high", "xhigh", "max", "ultra"},
			[]string{"standard"})
	}
	catalog := executionCatalog{}
	for _, model := range document.Models {
		if model.Slug == "" || (model.Visibility != "" && model.Visibility != "list") {
			continue
		}
		profile := modelProfile{Model: model.Slug, Speeds: []string{"standard"}}
		for _, level := range model.SupportedReasoningLevels {
			profile.Efforts = append(profile.Efforts, level.Effort)
		}
		if slices.Contains(model.AdditionalSpeedTiers, "fast") {
			profile.Speeds = append(profile.Speeds, "fast")
		}
		catalog.Profiles = append(catalog.Profiles, profile)
	}
	return filterCatalog(catalog, allowed,
		[]string{"low", "medium", "high", "xhigh", "max", "ultra"},
		[]string{"standard"})
}

func parseCodexSessionID(data []byte) (string, error) {
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var event struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			continue
		}
		if event.Type == "thread.started" && event.ThreadID != "" {
			return event.ThreadID, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("scan Codex JSON events: %w", err)
	}
	return "", fmt.Errorf("Codex did not report a thread id")
}

func discoverCodex(configured string) (string, error) {
	if configured != "" {
		path, err := exec.LookPath(configured)
		if err != nil {
			return "", fmt.Errorf("configured Codex CLI is unavailable: %w", err)
		}
		return path, nil
	}
	if path, err := exec.LookPath("codex"); err == nil {
		return path, nil
	}
	macAppBinary := "/Applications/ChatGPT.app/Contents/Resources/codex"
	if path, err := exec.LookPath(macAppBinary); err == nil {
		return path, nil
	}
	return "", fmt.Errorf("Codex CLI not found; set CODEX_BIN (checked PATH and %s)", filepath.Clean(macAppBinary))
}
