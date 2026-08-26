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
	binary         string
	workspace      string
	permissionMode string
}

func newClaudeAdapter(cfg Config) (*claudeAdapter, error) {
	binary, err := discoverClaude(cfg.ClaudeBinary)
	if err != nil {
		return nil, err
	}
	return &claudeAdapter{binary: binary, workspace: cfg.Workspace, permissionMode: cfg.ClaudePermissionMode}, nil
}

func (a *claudeAdapter) Run(ctx context.Context, previousSessionID, prompt string) (string, string, error) {
	sessionID := previousSessionID
	args := []string{"-p", "--output-format", "json", "--permission-mode", a.permissionMode, "--no-chrome"}
	if sessionID == "" {
		sessionID = newUUID()
		args = append(args, "--session-id", sessionID)
	} else {
		args = append(args, "--resume", sessionID)
	}
	result, err := runProcess(ctx, a.binary, args, a.workspace, prompt)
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
