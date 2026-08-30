package bridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

type claudeAdapter struct {
	binary            string
	workspace         string
	permissionMode    string
	systemInstruction string
	catalog           executionCatalog
}

const (
	claudeEffortEnvironment  = "CLAUDE_CODE_EFFORT_LEVEL"
	claudeDisableFastModeEnv = "CLAUDE_CODE_DISABLE_FAST_MODE"
)

func newClaudeAdapter(cfg Config) (*claudeAdapter, error) {
	binary, err := discoverClaude(cfg.ClaudeBinary)
	if err != nil {
		return nil, err
	}
	return &claudeAdapter{
		binary:         binary,
		workspace:      cfg.Workspace,
		permissionMode: cfg.ClaudePermissionMode,
		catalog:        loadClaudeCatalog(cfg.ClaudeAllowedModels),
	}, nil
}

func (a *claudeAdapter) Run(ctx context.Context, previousSessionID, prompt string, options executionOptions) (string, string, error) {
	sessionID := previousSessionID
	resume := sessionID != ""
	if sessionID == "" {
		sessionID = newUUID()
	}
	instructionFile, cleanupInstruction, err := materializeClaudeSystemInstruction(a.systemInstruction)
	if err != nil {
		return "", sessionID, err
	}
	defer cleanupInstruction()
	args := a.args(sessionID, resume, options, instructionFile)
	result, err := runProcessWithUnsetEnv(ctx, a.binary, args, a.workspace, prompt, claudeUnsetEnvironment(options))
	if err != nil {
		return "", sessionID, err
	}
	var response struct {
		Result    string `json:"result"`
		SessionID string `json:"session_id"`
		IsError   bool   `json:"is_error"`
	}
	// The CLI can append non-JSON notices (update hints and similar) around the
	// result object, so decode the first JSON object and ignore the rest.
	raw := bytes.TrimSpace(result.Stdout)
	if idx := bytes.IndexByte(raw, '{'); idx > 0 {
		raw = raw[idx:]
	}
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&response); err != nil {
		return "", sessionID, fmt.Errorf("parse Claude JSON response: %w; stdout: %s", err, truncateDiagnostic(result.Stdout))
	}
	if response.SessionID != "" {
		sessionID = response.SessionID
	}
	if response.IsError {
		return "", sessionID, fmt.Errorf("Claude returned an error: %s", strings.TrimSpace(response.Result))
	}
	if strings.TrimSpace(response.Result) == "" {
		return "", sessionID, fmt.Errorf("Claude returned an empty final response")
	}
	return strings.TrimSpace(response.Result), sessionID, nil
}

func (a *claudeAdapter) args(sessionID string, resume bool, options executionOptions, instructionFile string) []string {
	args := []string{"-p", "--output-format", "json", "--permission-mode", a.permissionMode, "--no-chrome"}
	if instructionFile != "" {
		args = append(args, "--append-system-prompt-file", instructionFile)
	}
	if options.Model != "" {
		args = append(args, "--model", options.Model)
	}
	if options.Effort != "" {
		args = append(args, "--effort", options.Effort)
	}
	switch options.Speed {
	case "standard":
		args = append(args, "--settings", `{"fastMode":false}`)
	case "fast":
		args = append(args, "--settings", `{"fastMode":true}`)
	}
	if resume {
		return append(args, "--resume", sessionID)
	}
	return append(args, "--session-id", sessionID)
}

func materializeClaudeSystemInstruction(instruction string) (string, func(), error) {
	cleanup := func() {}
	if strings.TrimSpace(instruction) == "" {
		return "", cleanup, nil
	}
	file, err := os.CreateTemp("", "yourown-chat-claude-system-*.txt")
	if err != nil {
		return "", cleanup, fmt.Errorf("create managed Claude system instruction: %w", err)
	}
	path := file.Name()
	cleanup = func() { _ = os.Remove(path) }
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		cleanup()
		return "", func() {}, fmt.Errorf("protect managed Claude system instruction: %w", err)
	}
	if _, err := file.WriteString(instruction); err != nil {
		_ = file.Close()
		cleanup()
		return "", func() {}, fmt.Errorf("write managed Claude system instruction: %w", err)
	}
	if err := file.Close(); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("close managed Claude system instruction: %w", err)
	}
	return path, cleanup, nil
}

func claudeUnsetEnvironment(options executionOptions) []string {
	var unset []string
	if options.Effort != "" {
		unset = append(unset, claudeEffortEnvironment)
	}
	if options.Speed != "" {
		unset = append(unset, claudeDisableFastModeEnv)
	}
	return unset
}

func (a *claudeAdapter) ExecutionCatalog() executionCatalog {
	return a.catalog
}

func loadClaudeCatalog(allowed []string) executionCatalog {
	catalog := executionCatalog{Profiles: []modelProfile{
		{
			Model:   "fable",
			Efforts: []string{"low", "medium", "high", "xhigh", "max"},
			Speeds:  []string{"standard"},
		},
		{
			Model:  "haiku",
			Speeds: []string{"standard"},
		},
		{
			Model:   "opus",
			Efforts: []string{"low", "medium", "high", "xhigh", "max"},
			Speeds:  []string{"standard", "fast"},
		},
		{
			Model:   "sonnet",
			Efforts: []string{"low", "medium", "high", "xhigh", "max"},
			Speeds:  []string{"standard"},
		},
	}}
	return filterCatalog(catalog, allowed,
		[]string{"low", "medium", "high", "xhigh", "max"},
		[]string{"standard"})
}

func discoverClaude(configured string) (string, error) {
	if configured != "" {
		path, err := exec.LookPath(configured)
		if err != nil {
			return "", fmt.Errorf("configured Claude Code CLI is unavailable: %w", err)
		}
		return path, nil
	}
	if path, err := exec.LookPath("claude"); err == nil {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err == nil {
		pattern := filepath.Join(home, "Library", "Application Support", "Claude", "claude-code", "*", "claude.app", "Contents", "MacOS", "claude")
		matches, _ := filepath.Glob(pattern)
		sort.Strings(matches)
		for i := len(matches) - 1; i >= 0; i-- {
			if path, pathErr := exec.LookPath(matches[i]); pathErr == nil {
				return path, nil
			}
		}
	}
	return "", fmt.Errorf("Claude Code CLI not found; install it or set CLAUDE_BIN")
}

func truncateDiagnostic(raw []byte) string {
	const maxDiagnostic = 1024
	message := strings.TrimSpace(string(raw))
	if len(message) > maxDiagnostic {
		message = message[:maxDiagnostic] + " [truncated]"
	}
	return message
}

func newUUID() string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		panic(err)
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(value[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}
