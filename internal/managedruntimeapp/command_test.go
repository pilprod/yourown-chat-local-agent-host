package managedruntimeapp

import (
	"os"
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

func TestLoadLaunchInputSeparatesNativeEnvironmentAndContainerFiles(t *testing.T) {
	t.Setenv(configEnvironment, `{"version":"native"}`)
	t.Setenv(agentCardEnvironment, `{"name":"native"}`)
	t.Setenv(activationEnvironment, "sha256:"+strings.Repeat("a", 64))
	t.Setenv(readinessTokenEnvironment, strings.Repeat("b", 64))
	config, card, activation, token, err := loadLaunchInput(false, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if string(config) != `{"version":"native"}` || string(card) != `{"name":"native"}` || activation != "sha256:"+strings.Repeat("a", 64) || token != strings.Repeat("b", 64) {
		t.Fatalf("native launch input = %q, %q, %q, %q", config, card, activation, token)
	}
	if _, _, _, _, err := loadLaunchInput(true, t.TempDir(), t.TempDir()); err == nil {
		t.Fatal("container launch accepted declarative environment input")
	}
}

func TestLoadContainerLaunchInputUsesOnlyOwnerFiles(t *testing.T) {
	for _, name := range []string{configEnvironment, agentCardEnvironment, activationEnvironment, readinessTokenEnvironment} {
		unsetEnvironmentForTest(t, name)
	}
	directory := t.TempDir()
	secretDirectory := t.TempDir()
	writeContainerInput(t, directory, "config.json", `{"version":"container"}`)
	writeContainerInput(t, directory, "agent-card.json", `{"name":"container"}`)
	writeContainerInput(t, directory, "activation", "sha256:"+strings.Repeat("c", 64))
	writeContainerInput(t, secretDirectory, "transport-token", strings.Repeat("d", 64))
	config, card, activation, token, err := loadLaunchInput(true, directory, secretDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if string(config) != `{"version":"container"}` || string(card) != `{"name":"container"}` || activation != "sha256:"+strings.Repeat("c", 64) || token != strings.Repeat("d", 64) {
		t.Fatalf("container launch input = %q, %q, %q, %q", config, card, activation, token)
	}
	if _, err := os.Lstat(filepath.Join(secretDirectory, "transport-token")); !os.IsNotExist(err) {
		t.Fatalf("consumed transport token still exists: %v", err)
	}
}

func unsetEnvironmentForTest(t *testing.T, name string) {
	t.Helper()
	value, present := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if present {
			_ = os.Setenv(name, value)
		} else {
			_ = os.Unsetenv(name)
		}
	})
}

func writeContainerInput(t *testing.T, directory, name, content string) {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
}
