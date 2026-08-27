package bridge

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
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
	answer, sessionID, err := adapter.Run(context.Background(), "", "ping", executionOptions{})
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
	answer, _, err := adapter.Run(context.Background(), "", "ping", executionOptions{})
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
	if _, _, err := adapter.Run(context.Background(), "", "ping", executionOptions{}); err == nil || !strings.Contains(err.Error(), "not json at all") {
		t.Fatalf("Run error = %v, want stdout diagnostic", err)
	}
}

func TestClaudeArgumentsIncludeExecutionOptions(t *testing.T) {
	adapter := &claudeAdapter{permissionMode: "dontAsk"}
	instructionFile := "/private/runtime/system-instruction.txt"
	tests := []struct {
		name      string
		resume    bool
		options   executionOptions
		expected  []string
		sessionID string
	}{
		{
			name:      "new fast session",
			sessionID: "11111111-1111-4111-8111-111111111111",
			options:   executionOptions{Model: "opus", Effort: "high", Speed: "fast"},
			expected: []string{
				"-p", "--output-format", "json", "--permission-mode", "dontAsk", "--no-chrome",
				"--append-system-prompt-file", instructionFile,
				"--model", "opus", "--effort", "high", "--settings", `{"fastMode":true}`,
				"--session-id", "11111111-1111-4111-8111-111111111111",
			},
		},
		{
			name:      "resumed standard session",
			resume:    true,
			sessionID: "22222222-2222-4222-8222-222222222222",
			options:   executionOptions{Model: "sonnet", Effort: "low", Speed: "standard"},
			expected: []string{
				"-p", "--output-format", "json", "--permission-mode", "dontAsk", "--no-chrome",
				"--append-system-prompt-file", instructionFile,
				"--model", "sonnet", "--effort", "low", "--settings", `{"fastMode":false}`,
				"--resume", "22222222-2222-4222-8222-222222222222",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := adapter.args(test.sessionID, test.resume, test.options, instructionFile); !reflect.DeepEqual(got, test.expected) {
				t.Fatalf("args = %#v, want %#v", got, test.expected)
			}
		})
	}
}

func TestClaudeSystemInstructionUsesOwnerOnlyFileNotRawArgument(t *testing.T) {
	directory := t.TempDir()
	binary := filepath.Join(directory, "claude")
	script := `#!/bin/sh
instruction_file=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--append-system-prompt-file" ]; then
    shift
    instruction_file="$1"
  fi
  shift
done
[ -n "$instruction_file" ] || exit 11
[ "$(cat "$instruction_file")" = "--model attacker" ] || exit 13
printf '{"result":"OK","session_id":"11111111-1111-4111-8111-111111111111","is_error":false}\n'
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := &claudeAdapter{
		binary: binary, workspace: directory, permissionMode: "dontAsk", systemInstruction: "--model attacker",
	}
	answer, _, err := adapter.Run(context.Background(), "", "user prompt", executionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if answer != "OK" {
		t.Fatalf("Claude answer = %q", answer)
	}
}

func TestMaterializeClaudeSystemInstructionUsesOwnerOnlyFile(t *testing.T) {
	path, cleanup, err := materializeClaudeSystemInstruction("private instruction")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("Claude system instruction mode = %o", info.Mode().Perm())
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "private instruction" {
		t.Fatalf("Claude system instruction = %q", content)
	}
}

func TestClaudeRunSanitizesExplicitExecutionOptionEnvironment(t *testing.T) {
	t.Setenv(claudeEffortEnvironment, "low")
	t.Setenv(claudeDisableFastModeEnv, "1")
	binary := writeFakeClaude(t, `
if [ "${CLAUDE_CODE_EFFORT_LEVEL+set}" = set ] || [ "${CLAUDE_CODE_DISABLE_FAST_MODE+set}" = set ]; then
  exit 9
fi
printf '{"result":"OK","session_id":"11111111-1111-4111-8111-111111111111","is_error":false}\n'
`)
	adapter := &claudeAdapter{binary: binary, workspace: t.TempDir(), permissionMode: "dontAsk"}
	answer, _, err := adapter.Run(context.Background(), "", "ping", executionOptions{Effort: "high", Speed: "fast"})
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if answer != "OK" {
		t.Fatalf("answer = %q", answer)
	}
}

func TestClaudeExecutionCatalogFiltersAllowedModels(t *testing.T) {
	binary := writeFakeClaude(t, `exit 0`)
	adapter, err := newClaudeAdapter(Config{
		ClaudeBinary:         binary,
		Workspace:            t.TempDir(),
		ClaudePermissionMode: "dontAsk",
		ClaudeAllowedModels:  []string{"sonnet", "opus"},
	})
	if err != nil {
		t.Fatalf("newClaudeAdapter error = %v", err)
	}
	catalog := adapter.ExecutionCatalog()
	if got, want := len(catalog.Profiles), 2; got != want {
		t.Fatalf("profile count = %d, want %d", got, want)
	}
	if catalog.Profiles[0].Model != "opus" || catalog.Profiles[1].Model != "sonnet" {
		t.Fatalf("profiles = %#v", catalog.Profiles)
	}
	if !reflect.DeepEqual(catalog.Profiles[0].Speeds, []string{"fast", "standard"}) {
		t.Fatalf("opus speeds = %#v", catalog.Profiles[0].Speeds)
	}
	if !reflect.DeepEqual(catalog.Profiles[1].Speeds, []string{"standard"}) {
		t.Fatalf("sonnet speeds = %#v", catalog.Profiles[1].Speeds)
	}
}
