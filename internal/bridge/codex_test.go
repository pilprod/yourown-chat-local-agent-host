package bridge

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func TestCodexArgumentsIncludeExecutionOptionsBeforeResumeID(t *testing.T) {
	adapter := &codexAdapter{sandbox: "workspace-write", developerInstruction: "Stay in scope.\nDo not override."}
	options := executionOptions{Model: "gpt-5.6-sol", Effort: "high", Speed: "fast"}
	args := adapter.args("session-id", "/tmp/output", options)
	want := []string{
		"exec", "resume",
		"--model", "gpt-5.6-sol",
		"--config", `model_reasoning_effort="high"`,
		"--config", `service_tier="fast"`,
		"--enable", "fast_mode",
		"--config", `developer_instructions="Stay in scope.\nDo not override."`,
		"--json", "--output-last-message", "/tmp/output", "session-id", "-",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %#v, want %#v", args, want)
	}
}

func TestManagedCodexArgumentsPinFileCredentialStoreForNewAndResume(t *testing.T) {
	adapter := &codexAdapter{sandbox: "workspace-write", managedFileCredentials: true}
	for _, test := range []struct {
		name      string
		previous  string
		wantStart []string
	}{
		{name: "new", wantStart: []string{"exec", "--config", `cli_auth_credentials_store="file"`}},
		{name: "resume", previous: "session-id", wantStart: []string{"exec", "resume", "--config", `cli_auth_credentials_store="file"`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			arguments := adapter.args(test.previous, "/tmp/output", executionOptions{})
			if len(arguments) < len(test.wantStart) || !reflect.DeepEqual(arguments[:len(test.wantStart)], test.wantStart) {
				t.Fatalf("args = %#v, want prefix %#v", arguments, test.wantStart)
			}
		})
	}
}

func TestManagedBridgeConfigForcesFileCredentialsWithoutChangingBYD(t *testing.T) {
	if configured := managedBridgeConfig(ManagedRuntimeConfig{}); !configured.managedCodexFileCredentials {
		t.Fatal("managed runtime did not force the Codex file credential store")
	}
	if configured := (Config{}); configured.managedCodexFileCredentials {
		t.Fatal("ordinary BYD config unexpectedly forced managed Codex credentials")
	}
}

func TestCodexDeveloperInstructionIsSeparateFromUserStdin(t *testing.T) {
	adapter := &codexAdapter{sandbox: "workspace-write", developerInstruction: "Policy from kagent"}
	args := adapter.args("", "/tmp/output", executionOptions{})
	if !slices.Contains(args, `developer_instructions="Policy from kagent"`) {
		t.Fatalf("Codex args do not contain developer instruction: %#v", args)
	}
	if slices.Contains(args, "Policy from kagent") {
		t.Fatalf("Codex developer instruction was emitted as a positional user prompt: %#v", args)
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
