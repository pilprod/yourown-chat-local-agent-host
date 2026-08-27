package managedruntimeapp

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateListenAddressSeparatesNativeAndContainerBoundary(t *testing.T) {
	tests := []struct {
		name      string
		address   string
		container bool
		valid     bool
	}{
		{name: "native IPv4", address: "127.0.0.1:18081", valid: true},
		{name: "native IPv6", address: "[::1]:18081", valid: true},
		{name: "native wildcard", address: "0.0.0.0:18081"},
		{name: "native hostname", address: "localhost:18081"},
		{name: "container exact", address: "0.0.0.0:8081", container: true, valid: true},
		{name: "container loopback", address: "127.0.0.1:8081", container: true},
		{name: "container arbitrary", address: "0.0.0.0:18081", container: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateListenAddress(test.address, test.container)
			if (err == nil) != test.valid {
				t.Fatalf("validateListenAddress() error = %v, valid = %t", err, test.valid)
			}
		})
	}
}

func TestExecuteRejectsMissingOrInvalidReadinessTokenBeforeProviderDiscovery(t *testing.T) {
	workspace := t.TempDir()
	t.Chdir(workspace)
	t.Setenv("KAGENT_CONFIG_JSON", `{"version":"v2","runtime":"codex","root":{"templateName":"agent-one","model":{"provider":"OpenAI","name":"gpt-5"}}}`)
	t.Setenv("KAGENT_AGENT_CARD_JSON", `{"name":"agent_one","version":"v2","supportedInterfaces":[{"url":"http://127.0.0.1:80","protocolBinding":"GRPC","protocolVersion":"1.0"}],"defaultInputModes":["text"],"defaultOutputModes":["text"]}`)
	t.Setenv(activationEnvironment, "sha256:"+strings.Repeat("b", 64))
	for _, token := range []string{"", strings.Repeat("A", 64)} {
		t.Run("token-"+token, func(t *testing.T) {
			t.Setenv(readinessTokenEnvironment, token)
			var stdout, stderr strings.Builder
			err := Execute(t.Context(), []string{"serve", "--listen", "127.0.0.1:18081"}, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), "readiness token is invalid") {
				t.Fatalf("Execute() error = %v", err)
			}
			if token != "" && strings.Contains(err.Error(), token) {
				t.Fatalf("Execute() leaked readiness token: %v", err)
			}
		})
	}
}

func TestManagedStateFileIsNamespacedByExactActivation(t *testing.T) {
	cache := t.TempDir()
	first, err := managedStateFile(cache, "sha256:"+strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	second, err := managedStateFile(cache, "sha256:"+strings.Repeat("b", 64))
	if err != nil {
		t.Fatal(err)
	}
	if first == second || filepath.Dir(first) != filepath.Dir(second) {
		t.Fatalf("managed state paths = %q and %q", first, second)
	}
	if _, err := managedStateFile(cache, strings.Repeat("a", 64)); err == nil {
		t.Fatal("managedStateFile() accepted an unfenced activation")
	}
}
