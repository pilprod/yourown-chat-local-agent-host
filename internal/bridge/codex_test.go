package bridge

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCodexArgumentsIncludeExecutionOptionsBeforeResumeID(t *testing.T) {
	adapter := &codexAdapter{sandbox: "workspace-write"}
	options := executionOptions{Model: "gpt-5.6-sol", Effort: "high", Speed: "fast"}
	args := adapter.args("session-id", "/tmp/output", options, invocationInstruction{Text: "review carefully", Present: true})
	want := []string{
		"exec", "resume",
		"--model", "gpt-5.6-sol",
		"--config", `model_reasoning_effort="high"`,
		"--config", `service_tier="fast"`,
		"--enable", "fast_mode",
		"--ignore-user-config",
		"--config", `developer_instructions="review carefully"`,
		"--json", "--output-last-message", "/tmp/output", "session-id", "-",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %#v, want %#v", args, want)
	}
}

func TestCodexStandardSpeedIsExplicit(t *testing.T) {
	args := appendCodexExecutionOptions(nil, executionOptions{Model: "gpt-test", Effort: "low", Speed: "standard"})
	want := []string{
		"--model", "gpt-test",
		"--config", `model_reasoning_effort="low"`,
		"--config", `service_tier="default"`,
		"--disable", "fast_mode",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %#v, want %#v", args, want)
	}
}

func TestCodexNativeWorkspaceWriteCommandUsesInvocationPolicy(t *testing.T) {
	adapter := &codexAdapter{sandbox: "workspace-write"}
	args := adapter.args("", "/tmp/output", executionOptions{}, invocationInstruction{Text: "native policy", Present: true})
	want := []string{
		"exec", "--ignore-user-config", "--config", `developer_instructions="native policy"`,
		"--json", "--color", "never", "--approve-for-me",
		"--output-last-message", "/tmp/output", "-",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %#v, want %#v", args, want)
	}
}

func TestCodexDockerCommandUsesExternalSandboxAndInvocationPolicy(t *testing.T) {
	adapter := &codexAdapter{sandbox: "danger-full-access"}
	args := adapter.args("", "/tmp/output", executionOptions{}, invocationInstruction{Text: "container policy", Present: true})
	want := []string{
		"exec", "--ignore-user-config", "--config", `developer_instructions="container policy"`,
		"--json", "--color", "never",
		"--dangerously-bypass-approvals-and-sandbox",
		"--output-last-message", "/tmp/output", "-",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %#v, want %#v", args, want)
	}
}

func TestCodexDockerCommandPersistsExternalSandboxAndPolicyOnResume(t *testing.T) {
	adapter := &codexAdapter{sandbox: "danger-full-access"}
	args := adapter.args("session-id", "/tmp/output", executionOptions{}, invocationInstruction{Text: "container policy", Present: true})
	want := []string{
		"exec", "resume", "--ignore-user-config", "--config", `developer_instructions="container policy"`,
		"--dangerously-bypass-approvals-and-sandbox",
		"--json", "--output-last-message", "/tmp/output", "session-id", "-",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %#v, want %#v", args, want)
	}
}

func TestCodexInvocationInstructionIsScopedOnInitialAndResumeCommands(t *testing.T) {
	adapter := &codexAdapter{sandbox: "read-only"}
	instruction := invocationInstruction{Text: "line one\nline two", Present: true}
	for _, args := range [][]string{
		adapter.args("", "/tmp/output", executionOptions{}, instruction),
		adapter.args("session-id", "/tmp/output", executionOptions{}, instruction),
	} {
		joined := strings.Join(args, "\x00")
		if !strings.Contains(joined, "--ignore-user-config") || !strings.Contains(joined, `developer_instructions="line one\nline two"`) {
			t.Fatalf("Codex invocation policy missing from args: %#v", args)
		}
		if args[len(args)-1] != "-" {
			t.Fatalf("prompt is not supplied exclusively on stdin: %#v", args)
		}
	}
}

func TestCodexExecutionCatalogUsesBundledModelCapabilities(t *testing.T) {
	directory := t.TempDir()
	binary := filepath.Join(directory, "codex")
	script := `#!/bin/sh
printf '%s' '{"models":[
  {"slug":"gpt-fast","visibility":"list","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}],"additional_speed_tiers":["fast"]},
  {"slug":"hidden","visibility":"hide","supported_reasoning_levels":[{"effort":"high"}]}
]}'
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	catalog := loadCodexCatalog(binary, directory, nil)
	want := executionCatalog{Profiles: []modelProfile{{
		Model:   "gpt-fast",
		Efforts: []string{"high", "low"},
		Speeds:  []string{"fast", "standard"},
	}}}
	if !reflect.DeepEqual(catalog, want) {
		t.Fatalf("catalog = %#v, want %#v", catalog, want)
	}
}
