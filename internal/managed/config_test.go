package managed

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestDecodeConfigAcceptsCanonicalOwnerCapacity(t *testing.T) {
	configured := testConfig(t)
	raw := marshalConfig(t, configured)

	decoded, err := DecodeConfig(raw)
	if err != nil {
		t.Fatalf("DecodeConfig() error = %v", err)
	}
	if decoded.Version != ConfigVersionV3 || len(decoded.Capacities) != 1 {
		t.Fatalf("decoded config = %#v", decoded)
	}
}

func TestDecodeConfigRejectsForbiddenAndMalformedFields(t *testing.T) {
	configured := testConfig(t)
	base := string(marshalConfig(t, configured))
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "duplicate key", raw: strings.Replace(base, `"version":"v3"`, `"version":"v3","version":"v3"`, 1), want: "duplicate JSON object key"},
		{name: "credentials", raw: addCapacityField(base, `"credentials":{"token":"secret"}`), want: "exactly the documented fields"},
		{name: "environment", raw: addCapacityField(base, `"env":{"OPENAI_API_KEY":"secret"}`), want: "exactly the documented fields"},
		{name: "MCP", raw: addCapacityField(base, `"mcpServers":[{"url":"https://mcp.example"}]`), want: "exactly the documented fields"},
		{name: "runner profile", raw: addCapacityField(base, `"runnerProfile":"/tmp/profile.json"`), want: "exactly the documented fields"},
		{name: "sandbox class", raw: addCapacityField(base, `"sandboxClass":"client-forged"`), want: "exactly the documented fields"},
		{name: "scheduling labels", raw: addCapacityField(base, `"labels":{"privileged":"true"}`), want: "exactly the documented fields"},
		{name: "compute capacity", raw: addCapacityField(base, `"cpuMilli":64000`), want: "exactly the documented fields"},
		{name: "instruction", raw: addCapacityField(base, `"instruction":"locally selected"`), want: "exactly the documented fields"},
		{name: "skills", raw: addCapacityField(base, `"skills":["local-owner-selected"]`), want: "exactly the documented fields"},
		{name: "endpoint", raw: addCapacityField(base, `"endpoint":"https://cluster.example"`), want: "exactly the documented fields"},
		{name: "command", raw: addCapacityField(base, `"command":"sh"`), want: "exactly the documented fields"},
		{name: "arguments", raw: addCapacityField(base, `"args":["-c","id"]`), want: "exactly the documented fields"},
		{name: "top-level enrollment", raw: strings.Replace(base, `"capacities":`, `"enrollment":{"token":"secret"},"capacities":`, 1), want: "exactly the documented fields"},
		{name: "missing slot profile", raw: strings.Replace(base, `,"slotProfileId":"`+configured.Capacities[0].SlotProfileID+`"`, "", 1), want: "exactly the documented fields"},
		{name: "missing root", raw: strings.Replace(base, `,"root":"`+configured.Capacities[0].Root+`"`, "", 1), want: "exactly the documented fields"},
		{name: "unpaired surrogate", raw: strings.Replace(base, `"id":"codex"`, `"id":"\ud800"`, 1), want: "high surrogate"},
		{name: "multiple documents", raw: base + `{}`, want: "multiple JSON values"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeConfig([]byte(test.raw))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("DecodeConfig() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestDecodeConfigRejectsV2WithoutReinterpretingCapacityAuthority(t *testing.T) {
	raw := []byte(`{
		"version":"v2",
		"capacities":[{
			"id":"codex",
			"runtime":"codex",
			"launcher":"native",
			"slots":2,
			"root":"/private/managed"
		}]
	}`)

	_, err := DecodeConfig(raw)
	want := `managed owner config version must be "v3"; earlier versions are not reinterpreted`
	if err == nil || err.Error() != want {
		t.Fatalf("DecodeConfig(v2) error = %q, want %q", err, want)
	}
}

func TestDecodeConfigRejectsNonCanonicalCapacityPolicy(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{name: "unknown version", mutate: func(config *Config) { config.Version = "v4" }, want: "version must be"},
		{name: "no capacities", mutate: func(config *Config) { config.Capacities = []Capacity{} }, want: "at least one capacity"},
		{name: "invalid ID", mutate: func(config *Config) { config.Capacities[0].ID = "Codex" }, want: "lowercase DNS label"},
		{name: "unsupported runtime", mutate: func(config *Config) { config.Capacities[0].Runtime = "shell" }, want: "runtime must be"},
		{name: "unsupported launcher", mutate: func(config *Config) { config.Capacities[0].Launcher = "remote" }, want: "launcher must be"},
		{name: "empty slot profile", mutate: func(config *Config) { config.Capacities[0].SlotProfileID = "" }, want: "slot profile ID"},
		{name: "invalid slot profile", mutate: func(config *Config) { config.Capacities[0].SlotProfileID = "-operator-profile" }, want: "slot profile ID"},
		{name: "oversized slot profile", mutate: func(config *Config) {
			config.Capacities[0].SlotProfileID = strings.Repeat("a", maxSlotProfileIDBytes+1)
		}, want: "slot profile ID"},
		{name: "zero slots", mutate: func(config *Config) { config.Capacities[0].Slots = 0 }, want: "advertised slots must be"},
		{name: "too many slots", mutate: func(config *Config) { config.Capacities[0].Slots = maxCapacitySlots + 1 }, want: "advertised slots must be"},
		{name: "non-normalized root", mutate: func(config *Config) { config.Capacities[0].Root += "/../managed" }, want: "root must be an absolute normalized path"},
		{name: "filesystem root", mutate: func(config *Config) { config.Capacities[0].Root = string(filepath.Separator) }, want: "must not be the filesystem root"},
		{name: "unsorted IDs", mutate: func(config *Config) {
			second := config.Capacities[0]
			second.ID = "alpha"
			config.Capacities = append(config.Capacities, second)
		}, want: "sorted unique IDs"},
		{name: "duplicate IDs", mutate: func(config *Config) { config.Capacities = append(config.Capacities, config.Capacities[0]) }, want: "sorted unique IDs"},
		{name: "nested roots", mutate: func(config *Config) {
			second := config.Capacities[0]
			second.ID = "zulu"
			second.Root = filepath.Join(config.Capacities[0].Root, "nested")
			config.Capacities = append(config.Capacities, second)
		}, want: "equal or non-overlapping"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configured := testConfig(t)
			test.mutate(&configured)
			_, err := DecodeConfig(marshalConfig(t, configured))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("DecodeConfig() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestDecodeConfigEnforcesSingleRegistrationSlotBoundary(t *testing.T) {
	configured := testConfig(t)
	configured.Capacities[0].Slots = maxSingleRegistrationSlots / 2
	second := configured.Capacities[0]
	second.ID = "zulu"
	second.Launcher = runner.ModeDocker
	second.Slots = maxSingleRegistrationSlots / 2
	configured.Capacities = append(configured.Capacities, second)

	decoded, err := DecodeConfig(marshalConfig(t, configured))
	if err != nil {
		t.Fatalf("DecodeConfig(%d slots) error = %v", maxSingleRegistrationSlots, err)
	}
	if got := decoded.Capacities[0].Slots + decoded.Capacities[1].Slots; got != maxSingleRegistrationSlots {
		t.Fatalf("decoded total advertised slots = %d", got)
	}
	if decoded.Capacities[0].Launcher != runner.ModeNative || decoded.Capacities[1].Launcher != runner.ModeDocker {
		t.Fatalf("decoded launchers = %q and %q", decoded.Capacities[0].Launcher, decoded.Capacities[1].Launcher)
	}

	configured.Capacities[1].Slots++
	_, err = DecodeConfig(marshalConfig(t, configured))
	want := "managed owner config advertises 257 slots; the single-registration MVP supports at most 256, and larger capacities require registration sharding"
	if err == nil || err.Error() != want {
		t.Fatalf("DecodeConfig(257 slots) error = %q, want %q", err, want)
	}
}

func TestDecodeConfigRejectsOversizedSingleCapacityAsRegistrationSharding(t *testing.T) {
	configured := testConfig(t)
	configured.Capacities[0].Slots = maxSingleRegistrationSlots + 1
	_, err := DecodeConfig(marshalConfig(t, configured))
	want := "managed owner config advertises 257 slots; the single-registration MVP supports at most 256, and larger capacities require registration sharding"
	if err == nil || err.Error() != want {
		t.Fatalf("DecodeConfig() error = %q, want %q", err, want)
	}
}

func TestLoadConfigRequiresOwnerOnlyRegularNonSymlinkFile(t *testing.T) {
	directory := t.TempDir()
	configured := testConfig(t)
	securePath := filepath.Join(directory, "managed.json")
	if err := os.WriteFile(securePath, marshalConfig(t, configured), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(securePath); err != nil {
		t.Fatalf("LoadConfig(owner-only) error = %v", err)
	}

	if err := os.Chmod(securePath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(securePath); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Fatalf("LoadConfig(world-readable) error = %v", err)
	}
	if err := os.Chmod(securePath, 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(directory, "managed-link.json")
	if err := os.Symlink(securePath, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(linkPath); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("LoadConfig(symlink) error = %v", err)
	}
	if _, err := LoadConfig(filepath.Join("relative", "managed.json")); err == nil || !strings.Contains(err.Error(), "absolute and normalized") {
		t.Fatalf("LoadConfig(relative) error = %v", err)
	}
}

func testConfig(t *testing.T) Config {
	t.Helper()
	base := t.TempDir()
	return Config{
		Version: ConfigVersionV3,
		Capacities: []Capacity{{
			ID:            "codex",
			Runtime:       materialize.ProviderCodex,
			Launcher:      runner.ModeNative,
			SlotProfileID: "codex-hardened",
			Slots:         2,
			Root:          filepath.Join(base, "managed"),
		}},
	}
}

func marshalConfig(t *testing.T, config Config) []byte {
	t.Helper()
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func addCapacityField(raw, field string) string {
	return strings.Replace(raw, `"root":`, field+`,"root":`, 1)
}
