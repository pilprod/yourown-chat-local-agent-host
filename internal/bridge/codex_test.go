package bridge

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCodexArgumentsIncludeExecutionOptionsBeforeResumeID(t *testing.T) {
	adapter := &codexAdapter{sandbox: "workspace-write"}
	options := executionOptions{Model: "gpt-5.6-sol", Effort: "high", Speed: "fast"}
	args := adapter.args("session-id", "/tmp/output", options)
	want := []string{
		"exec", "resume",
		"--model", "gpt-5.6-sol",
		"--config", `model_reasoning_effort="high"`,
		"--config", `service_tier="fast"`,
		"--enable", "fast_mode",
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

func TestCodexDangerFullAccessUsesExternalSandboxFlag(t *testing.T) {
	adapter := &codexAdapter{sandbox: "danger-full-access"}
	args := adapter.args("", "/tmp/output", executionOptions{})
	want := []string{
		"exec", "--json", "--color", "never",
		"--dangerously-bypass-approvals-and-sandbox",
		"--output-last-message", "/tmp/output", "-",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %#v, want %#v", args, want)
	}
}

func TestCodexDangerFullAccessPersistsOnResume(t *testing.T) {
	adapter := &codexAdapter{sandbox: "danger-full-access"}
	args := adapter.args("session-id", "/tmp/output", executionOptions{})
	want := []string{
		"exec", "resume", "--dangerously-bypass-approvals-and-sandbox",
		"--json", "--output-last-message", "/tmp/output", "session-id", "-",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %#v, want %#v", args, want)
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
