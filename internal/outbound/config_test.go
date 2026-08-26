package outbound

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadConfigKeepsDefaultModeLocalOnly(t *testing.T) {
	clearConnectorEnvironment(t)
	t.Setenv("AGENT_HOST_BEARER_TOKEN", strings.Repeat("l", 32))

	config, err := LoadConfig("agent-01")
	if err != nil {
		t.Fatal(err)
	}
	if config != nil {
		t.Fatalf("LoadConfig() = %#v, want no outbound configuration", config)
	}
}

func TestLoadConfigRejectsPartialConnectorEnvironment(t *testing.T) {
	clearConnectorEnvironment(t)
	t.Setenv(envClusterID, "cluster-1")
	if _, err := LoadConfig("agent-01"); err == nil || !strings.Contains(err.Error(), envControlPlaneURL) {
		t.Fatalf("LoadConfig() error = %v", err)
	}
}

func TestLoadConfigRejectsRawConnectorTokenWithoutReadingIt(t *testing.T) {
	clearConnectorEnvironment(t)
	t.Setenv(envRawToken, "must-not-be-accepted")
	if _, err := LoadConfig("agent-01"); err == nil || !strings.Contains(err.Error(), envTokenFile) || strings.Contains(err.Error(), "must-not-be-accepted") {
		t.Fatalf("LoadConfig() error = %v", err)
	}
}

func TestLoadConfigBuildsSlotAndDefaultsToInstanceID(t *testing.T) {
	clearConnectorEnvironment(t)
	tokenFile := writeConnectorToken(t, 0o600)
	t.Setenv(envClusterID, "cluster-1")
	t.Setenv(envControlPlaneURL, "https://control.example.test/api")
	t.Setenv(envEndpoint, "https://gateway.example.test/external-agent")
	t.Setenv(envDeviceID, "device-1")
	t.Setenv(envTokenFile, tokenFile)

	config, err := LoadConfig("agent-01")
	if err != nil {
		t.Fatal(err)
	}
	if config == nil {
		t.Fatal("LoadConfig() returned local-only mode")
	}
	if config.Connector.Identity.ID.String() != "agent-01" || config.Connector.Identity.Device.ID.String() != "device-1" {
		t.Fatalf("connector identity = %#v", config.Connector.Identity)
	}
	if config.Connector.Cluster.ID.String() != "cluster-1" || config.Connector.Cluster.Connector.Endpoint.String() != "https://gateway.example.test/external-agent" {
		t.Fatalf("cluster profile = %#v", config.Connector.Cluster)
	}
	if config.MaxConcurrency != 1 || config.TokenFile != tokenFile {
		t.Fatalf("connector process config = %#v", config)
	}
}

func TestLoadConfigRejectsUnsafeConnectorValues(t *testing.T) {
	for name, mutate := range map[string]func(*testing.T){
		"non HTTPS endpoint":                 func(t *testing.T) { t.Setenv(envEndpoint, "http://gateway.example.test") },
		"concurrency above process capacity": func(t *testing.T) { t.Setenv(envMaxConcurrency, "2") },
		"group readable token":               func(t *testing.T) { t.Setenv(envTokenFile, writeConnectorToken(t, 0o640)) },
	} {
		t.Run(name, func(t *testing.T) {
			clearConnectorEnvironment(t)
			t.Setenv(envClusterID, "cluster-1")
			t.Setenv(envControlPlaneURL, "https://control.example.test/api")
			t.Setenv(envEndpoint, "https://gateway.example.test/external-agent")
			t.Setenv(envDeviceID, "device-1")
			t.Setenv(envTokenFile, writeConnectorToken(t, 0o600))
			mutate(t)
			if _, err := LoadConfig("agent-01"); err == nil {
				t.Fatal("LoadConfig() accepted unsafe connector configuration")
			}
		})
	}
}

func clearConnectorEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range connectorEnvironment {
		t.Setenv(name, "")
	}
	value, existed := os.LookupEnv(envRawToken)
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(envRawToken, value)
			return
		}
		_ = os.Unsetenv(envRawToken)
	})
	if err := os.Unsetenv(envRawToken); err != nil {
		t.Fatal(err)
	}
}

func writeConnectorToken(t *testing.T, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "connector.token")
	if err := os.WriteFile(path, []byte(strings.Repeat("c", 32)+"\n"), mode); err != nil {
		t.Fatal(err)
	}
	return path
}
