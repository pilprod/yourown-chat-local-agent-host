package managedruntime

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestNativeKagentClaudePreparedABIUsesOnlyOwnerBoundValues(t *testing.T) {
	config := kagentClaudeNativeConfigForTest(t)
	t.Setenv("ANTHROPIC_API_KEY", "ambient-secret-must-not-pass")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "ambient-token-must-not-pass")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "ambient-oauth-must-not-pass")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), ".claude"))
	t.Setenv("CLAUDE_BIN", "/tmp/untrusted-claude")
	t.Setenv(readinessEnvName, "ambient-readiness-must-not-pass")
	t.Setenv(transportEnvName, "ambient-transport-must-not-pass")

	activation := captureActivationWithContract(
		t, materialize.ProviderClaude, managedruntimecontract.KagentClaudeV1,
		testActorUID, testImage, validKagentClaudeConfigJSON(), 0, 0,
	)
	arguments, err := nativeArguments(config, activation)
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.TrimPrefix(activation.Digest(), "sha256:")
	dataDirectory := filepath.Join(config.SlotDirectory, "activations", activation.ActorUID, digest)
	wantArguments := []string{
		"--mode=external-host",
		"--data-dir=" + dataDirectory,
		"--workspace=" + config.Workspace,
		"--skill-repository-prefix=registry.example/coding-agent/skills/",
		"--claude-home=" + config.Native.ProviderHome,
		"--port=18081",
		"--claude-bin=" + config.Native.ProviderExecutable,
	}
	if !reflect.DeepEqual(arguments, wantArguments) {
		t.Fatalf("kagent Claude arguments = %#v, want %#v", arguments, wantArguments)
	}
	marker := filepath.Join(config.Native.ProviderHome, kagentClaudeHomeMarker)
	markerInfo, err := os.Lstat(marker)
	if err != nil || !markerInfo.Mode().IsRegular() || markerInfo.Mode().Perm() != 0o600 || markerInfo.Size() != 0 {
		t.Fatalf("Claude provider-home marker = %v, %v", markerInfo, err)
	}

	tokens := nativeLaunchTokens{readiness: strings.Repeat("a", 64), transport: strings.Repeat("b", 64)}
	environmentValues, err := nativeEnvironment(config, activation, tokens)
	if err != nil {
		t.Fatal(err)
	}
	environment := environmentMap(t, environmentValues)
	if environment[readinessEnvName] != tokens.readiness || environment[transportEnvName] != tokens.transport ||
		environment["KAGENT_CONFIG_JSON"] != string(activation.ConfigJSON) {
		t.Fatal("kagent Claude declarative environment or launch-token domains are incomplete")
	}
	for _, forbidden := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN",
		"CLAUDE_CONFIG_DIR", "CLAUDE_BIN", "GOOGLE_APPLICATION_CREDENTIALS",
	} {
		if _, exists := environment[forbidden]; exists {
			t.Fatalf("kagent Claude inherited forbidden environment %q", forbidden)
		}
	}
}

func TestKagentClaudeRuntimeContractFailsClosedOutsideNativeOwnerBinding(t *testing.T) {
	config := kagentClaudeNativeConfigForTest(t)
	config.Native.Arguments = []string{"--cluster-selected"}
	if _, err := canonicalConfig(config); err == nil || !strings.Contains(err.Error(), "constructed by the owner") {
		t.Fatalf("canonicalConfig(cluster argv) error = %v", err)
	}

	config = kagentClaudeNativeConfigForTest(t)
	config.Launcher = runner.ModeDocker
	config.Workspace = ""
	config.Native = NativeConfig{}
	config.Docker = DockerConfig{Executable: "docker", Image: testImage, Network: "bridge"}
	if _, err := canonicalConfig(config); err == nil || !strings.Contains(err.Error(), "requires the native launcher") {
		t.Fatalf("canonicalConfig(Docker) error = %v", err)
	}
}

func kagentClaudeNativeConfigForTest(t *testing.T) Config {
	t.Helper()
	config := kagentNativeConfigForTest(t)
	config.Runtime = materialize.ProviderClaude
	config.RuntimeContract = managedruntimecontract.KagentClaudeV1
	return config
}

func validKagentClaudeConfigJSON() []byte {
	return []byte(`{"version":"v2","runtime":"claude","root":{"templateName":"agent-template","instruction":"Stay scoped.","model":{"provider":"Anthropic","name":"claude-sonnet-4-6"}}}`)
}
