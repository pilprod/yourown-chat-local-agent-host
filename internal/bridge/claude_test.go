package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFakeClaude(t *testing.T, script string) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "fake-claude")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return binary
}

func TestClaudeRunIgnoresTrailingNoticeAfterJSON(t *testing.T) {
	binary := writeFakeClaude(t, `printf '{"result":"KAGENT_CLAUDE_OK","session_id":"11111111-1111-4111-8111-111111111111","is_error":false}\nClaude Code update available\n'`)
	adapter := &claudeAdapter{binary: binary, workspace: t.TempDir(), permissionMode: "dontAsk"}
	answer, sessionID, err := adapter.Run(context.Background(), "", "ping")
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if answer != "KAGENT_CLAUDE_OK" {
		t.Fatalf("answer = %q", answer)
	}
	if sessionID != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("sessionID = %q", sessionID)
	}
}

func TestClaudeRunIgnoresLeadingNoticeBeforeJSON(t *testing.T) {
	binary := writeFakeClaude(t, `printf 'Checking for updates\n{"result":"OK","session_id":"11111111-1111-4111-8111-111111111111","is_error":false}\n'`)
	adapter := &claudeAdapter{binary: binary, workspace: t.TempDir(), permissionMode: "dontAsk"}
	answer, _, err := adapter.Run(context.Background(), "", "ping")
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if answer != "OK" {
		t.Fatalf("answer = %q", answer)
	}
}

func TestClaudeRunParseErrorIncludesStdout(t *testing.T) {
	binary := writeFakeClaude(t, `printf 'not json at all\n'`)
	adapter := &claudeAdapter{binary: binary, workspace: t.TempDir(), permissionMode: "dontAsk"}
	if _, _, err := adapter.Run(context.Background(), "", "ping"); err == nil || !strings.Contains(err.Error(), "not json at all") {
		t.Fatalf("Run error = %v, want stdout diagnostic", err)
	}
}
