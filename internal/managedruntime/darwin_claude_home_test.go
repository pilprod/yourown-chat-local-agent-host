package managedruntime

import (
	"errors"
	"strings"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
)

func TestNativeEnvironmentUsesCurrentOSUserHomeOnlyForDarwinManagedClaude(t *testing.T) {
	config := kagentClaudeNativeConfigForTest(t)
	activation := captureActivationWithContract(
		t, materialize.ProviderClaude, managedruntimecontract.KagentClaudeV1,
		testActorUID, testImage, validKagentClaudeConfigJSON(), 0, 0,
	)
	tokens := nativeLaunchTokens{readiness: strings.Repeat("a", 64), transport: strings.Repeat("b", 64)}
	const verifiedHome = "/Users/verified-owner"

	environment, err := nativeEnvironmentForPlatform(
		config, activation, tokens, "", "darwin", func() (string, error) { return verifiedHome, nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	values := environmentMap(t, environment)
	if values["HOME"] != verifiedHome {
		t.Fatalf("Darwin managed Claude HOME = %q, want %q", values["HOME"], verifiedHome)
	}
	if _, exposed := values["CLAUDE_CONFIG_DIR"]; exposed {
		t.Fatal("adapter environment bypassed the exact owner-bound --claude-home argument")
	}

	tests := []struct {
		name   string
		goos   string
		mutate func(*Config)
	}{
		{name: "Linux Claude", goos: "linux", mutate: func(*Config) {}},
		{name: "legacy Darwin Claude", goos: "darwin", mutate: func(config *Config) { config.RuntimeContract = managedruntimecontract.ClientLocalV2 }},
		{name: "Darwin Codex", goos: "darwin", mutate: func(config *Config) {
			config.Runtime = materialize.ProviderCodex
			config.RuntimeContract = managedruntimecontract.KagentCodexV1
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			candidate := config
			test.mutate(&candidate)
			candidateTokens := tokens
			if candidate.RuntimeContract == managedruntimecontract.ClientLocalV2 {
				candidateTokens.transport = candidateTokens.readiness
			}
			called := false
			environment, err := nativeEnvironmentForPlatform(
				candidate, activation, candidateTokens, "", test.goos,
				func() (string, error) { called = true; return verifiedHome, nil },
			)
			if err != nil {
				t.Fatal(err)
			}
			if called {
				t.Fatal("current OS user home resolver was called outside Darwin managed Claude")
			}
			if got := environmentMap(t, environment)["HOME"]; got != candidate.SlotDirectory+"/home" {
				t.Fatalf("HOME = %q, want deterministic slot home", got)
			}
		})
	}
}

func TestNativeEnvironmentFailsClosedWithoutVerifiedDarwinClaudeHome(t *testing.T) {
	config := kagentClaudeNativeConfigForTest(t)
	activation := captureActivationWithContract(
		t, materialize.ProviderClaude, managedruntimecontract.KagentClaudeV1,
		testActorUID, testImage, validKagentClaudeConfigJSON(), 0, 0,
	)
	tokens := nativeLaunchTokens{readiness: strings.Repeat("a", 64), transport: strings.Repeat("b", 64)}
	_, err := nativeEnvironmentForPlatform(
		config, activation, tokens, "", "darwin", func() (string, error) { return "", errors.New("identity unavailable") },
	)
	if err == nil || !strings.Contains(err.Error(), "Keychain") || !strings.Contains(err.Error(), "identity unavailable") {
		t.Fatalf("unverified Darwin Claude home error = %v", err)
	}
}
