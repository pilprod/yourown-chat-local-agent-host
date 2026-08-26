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
	"strings"
)

type codexAdapter struct {
	binary    string
	workspace string
	sandbox   string
}

func newCodexAdapter(cfg Config) (*codexAdapter, error) {
	binary, err := discoverCodex(cfg.CodexBinary)
	if err != nil {
		return nil, err
	}
	return &codexAdapter{binary: binary, workspace: cfg.Workspace, sandbox: cfg.CodexSandbox}, nil
}

func (a *codexAdapter) Run(ctx context.Context, previousSessionID, prompt string) (string, string, error) {
	output, err := os.CreateTemp("", "local-agent-host-codex-*.txt")
	if err != nil {
		return "", "", fmt.Errorf("create Codex output file: %w", err)
	}
	outputPath := output.Name()
	if err := output.Close(); err != nil {
		return "", "", fmt.Errorf("close Codex output file: %w", err)
	}
	defer os.Remove(outputPath)

	args := a.args(previousSessionID, outputPath)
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

func (a *codexAdapter) args(previousSessionID, outputPath string) []string {
	if previousSessionID != "" {
		return []string{"exec", "resume", "--json", "--output-last-message", outputPath, previousSessionID, "-"}
	}

	args := []string{"exec", "--json", "--color", "never"}
	if a.sandbox == "workspace-write" {
		// --approve-for-me already selects the workspace-write sandbox and is
		// mutually exclusive with an explicit --sandbox in current Codex CLI.
		args = append(args, "--approve-for-me")
	} else {
		args = append(args, "--sandbox", a.sandbox)
	}
	return append(args, "--output-last-message", outputPath, "-")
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
