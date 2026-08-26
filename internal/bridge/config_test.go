package bridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadConfigPrefersCanonicalEnvironment(t *testing.T) {
	canonicalWorkspace := t.TempDir()
	legacyWorkspace := t.TempDir()
	canonicalState := filepath.Join(t.TempDir(), "canonical.json")
	legacyState := filepath.Join(t.TempDir(), "legacy.json")
	canonicalToken := strings.Repeat("c", 32)

	t.Setenv("AGENT_HOST_WORKSPACE", canonicalWorkspace)
	t.Setenv("BRIDGE_WORKSPACE", legacyWorkspace)
	t.Setenv("AGENT_HOST_STATE_FILE", canonicalState)
	t.Setenv("BRIDGE_STATE_FILE", legacyState)
	t.Setenv("AGENT_HOST_TURN_TIMEOUT", "7m")
	t.Setenv("BRIDGE_TURN_TIMEOUT", "9m")
	t.Setenv("AGENT_HOST_BEARER_TOKEN", canonicalToken)
	t.Setenv("BRIDGE_BEARER_TOKEN", strings.Repeat("l", 32))
	t.Setenv("AGENT_HOST_LISTEN", "127.0.0.1:8788")
	t.Setenv("BRIDGE_LISTEN", "127.0.0.1:8789")
	t.Setenv("AGENT_HOST_PUBLIC_BASE_URL", "http://127.0.0.1:8788/")
	t.Setenv("BRIDGE_PUBLIC_BASE_URL", "http://127.0.0.1:8789")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	canonicalWorkspace, err = resolveWorkspace(canonicalWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Workspace != canonicalWorkspace || cfg.StateFile != canonicalState || cfg.TurnTimeout != 7*time.Minute {
		t.Fatalf("canonical file config was not preferred: %#v", cfg)
	}
	if cfg.BearerToken != canonicalToken || cfg.ListenAddress != "127.0.0.1:8788" || cfg.PublicBaseURL != "http://127.0.0.1:8788" {
		t.Fatalf("canonical endpoint config was not preferred: %#v", cfg)
	}
}

func TestLoadConfigAcceptsLegacyEnvironment(t *testing.T) {
	for _, name := range []string{
		"AGENT_HOST_WORKSPACE",
		"AGENT_HOST_STATE_FILE",
		"AGENT_HOST_TURN_TIMEOUT",
		"AGENT_HOST_BEARER_TOKEN",
		"AGENT_HOST_LISTEN",
		"AGENT_HOST_PUBLIC_BASE_URL",
	} {
		unsetEnvForTest(t, name)
	}
	workspace := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "legacy.json")
	token := strings.Repeat("l", 32)
	t.Setenv("BRIDGE_WORKSPACE", workspace)
	t.Setenv("BRIDGE_STATE_FILE", stateFile)
	t.Setenv("BRIDGE_TURN_TIMEOUT", "11m")
	t.Setenv("BRIDGE_BEARER_TOKEN", token)
	t.Setenv("BRIDGE_LISTEN", "127.0.0.1:8790")
	t.Setenv("BRIDGE_PUBLIC_BASE_URL", "http://127.0.0.1:8790")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	workspace, err = resolveWorkspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Workspace != workspace || cfg.StateFile != stateFile || cfg.TurnTimeout != 11*time.Minute || cfg.BearerToken != token || cfg.ListenAddress != "127.0.0.1:8790" || cfg.PublicBaseURL != "http://127.0.0.1:8790" {
		t.Fatalf("legacy config was not loaded: %#v", cfg)
	}
}

func TestDefaultStateFileReusesLegacyState(t *testing.T) {
	cacheDir := t.TempDir()
	legacy := filepath.Join(cacheDir, "yourown-chat-client-bridge", "sessions.json")
	if err := os.MkdirAll(filepath.Dir(legacy), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := defaultStateFile(cacheDir); got != legacy {
		t.Fatalf("defaultStateFile() = %q, want legacy path %q", got, legacy)
	}

	current := filepath.Join(cacheDir, "yourown-chat-local-agent-host", "sessions.json")
	if err := os.MkdirAll(filepath.Dir(current), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(current, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := defaultStateFile(cacheDir); got != current {
		t.Fatalf("defaultStateFile() = %q, want current path %q", got, current)
	}
}

func TestExternalEndpointRequiresHTTPSAndStrongToken(t *testing.T) {
	strongToken := strings.Repeat("s", 32)
	for name, test := range map[string]struct {
		err error
	}{
		"external listener without token": {err: validateListener("0.0.0.0:8787", "")},
		"external public HTTP URL":        {err: validatePublicEndpoint("http://agent.example.com", strongToken)},
		"weak bearer token":               {err: validatePublicEndpoint("https://agent.example.com", "short")},
	} {
		t.Run(name, func(t *testing.T) {
			if test.err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
	if err := validatePublicEndpoint("https://agent.example.com", strongToken); err != nil {
		t.Fatalf("valid external endpoint rejected: %v", err)
	}
}

func TestLoadBearerTokenFromFile(t *testing.T) {
	for _, name := range []string{
		"AGENT_HOST_BEARER_TOKEN",
		"BRIDGE_BEARER_TOKEN",
		"AGENT_HOST_BEARER_TOKEN_FILE",
		"BRIDGE_BEARER_TOKEN_FILE",
	} {
		unsetEnvForTest(t, name)
	}
	path := filepath.Join(t.TempDir(), "bearer-token")
	want := strings.Repeat("t", 32)
	if err := os.WriteFile(path, []byte(want+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_HOST_BEARER_TOKEN_FILE", path)
	got, err := loadBearerToken()
	if err != nil || got != want {
		t.Fatalf("loadBearerToken() = %q, %v", got, err)
	}
	t.Setenv("AGENT_HOST_BEARER_TOKEN", want)
	if _, err := loadBearerToken(); err == nil {
		t.Fatal("expected token and token-file conflict")
	}
}

func TestParseModelList(t *testing.T) {
	models, err := parseModelList("gpt-5.6-sol, gpt-5.6-sol,custom/model")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(models, ","); got != "gpt-5.6-sol,custom/model" {
		t.Fatalf("models = %q", got)
	}
	if _, err := parseModelList("model;command"); err == nil {
		t.Fatal("expected unsafe model identifier to be rejected")
	}
}

func TestInstanceIDMustBeLowercaseDNSLabel(t *testing.T) {
	for _, value := range []string{"Agent-01", "agent_01", "agent.01", "-agent", "agent-"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("AGENT_HOST_INSTANCE_ID", value)
			if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "lowercase DNS label") {
				t.Fatalf("LoadConfig() error = %v", err)
			}
		})
	}
	t.Setenv("AGENT_HOST_INSTANCE_ID", "agent-01")
	if _, err := LoadConfig(); err != nil {
		t.Fatalf("LoadConfig() rejected DNS label: %v", err)
	}
}

func unsetEnvForTest(t *testing.T, name string) {
	t.Helper()
	value, existed := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(name, value)
			return
		}
		_ = os.Unsetenv(name)
	})
}
