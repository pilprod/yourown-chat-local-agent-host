//go:build darwin || linux

package managedproviderlogin

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
)

func TestLoginEnvironmentUsesCurrentOSUserHomeOnlyForDarwinManagedClaude(t *testing.T) {
	prepared := preparedSlot{
		slotHome:     filepath.Join(t.TempDir(), "slot-home"),
		providerHome: filepath.Join(t.TempDir(), "provider-home"),
	}
	const verifiedHome = "/Users/verified-owner"

	environment, err := loginEnvironmentForPlatform(
		"darwin", materialize.ProviderClaude, managedruntimecontract.KagentClaudeV1,
		prepared, mapLookup(nil), func() (string, error) { return verifiedHome, nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	values := environmentByName(t, environment)
	if values["HOME"] != verifiedHome || values["TMPDIR"] != prepared.slotHome ||
		values["CLAUDE_CONFIG_DIR"] != prepared.providerHome {
		t.Fatalf("Darwin managed Claude environment = %#v", values)
	}

	tests := []struct {
		name     string
		goos     string
		provider materialize.Provider
		contract managedruntimecontract.Contract
	}{
		{name: "Linux Claude", goos: "linux", provider: materialize.ProviderClaude, contract: managedruntimecontract.KagentClaudeV1},
		{name: "legacy Darwin Claude", goos: "darwin", provider: materialize.ProviderClaude, contract: managedruntimecontract.ClientLocalV2},
		{name: "Darwin Codex", goos: "darwin", provider: materialize.ProviderCodex, contract: managedruntimecontract.KagentCodexV1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			called := false
			environment, err := loginEnvironmentForPlatform(
				test.goos, test.provider, test.contract, prepared, mapLookup(nil),
				func() (string, error) { called = true; return verifiedHome, nil },
			)
			if err != nil {
				t.Fatal(err)
			}
			if called {
				t.Fatal("current OS user home resolver was called outside Darwin managed Claude")
			}
			if got := environmentByName(t, environment)["HOME"]; got != prepared.slotHome {
				t.Fatalf("HOME = %q, want slot home %q", got, prepared.slotHome)
			}
		})
	}
}

func TestLoginEnvironmentFailsClosedWithoutVerifiedDarwinClaudeHome(t *testing.T) {
	prepared := preparedSlot{slotHome: filepath.Join(t.TempDir(), "slot-home"), providerHome: filepath.Join(t.TempDir(), "provider-home")}
	_, err := loginEnvironmentForPlatform(
		"darwin", materialize.ProviderClaude, managedruntimecontract.KagentClaudeV1,
		prepared, mapLookup(nil), func() (string, error) { return "", errors.New("identity unavailable") },
	)
	if err == nil || !strings.Contains(err.Error(), "Keychain") || !strings.Contains(err.Error(), "identity unavailable") {
		t.Fatalf("unverified Darwin Claude home error = %v", err)
	}
}

func environmentByName(t *testing.T, environment []string) map[string]string {
	t.Helper()
	values := make(map[string]string, len(environment))
	for _, entry := range environment {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("invalid environment entry %q", entry)
		}
		values[name] = value
	}
	return values
}
