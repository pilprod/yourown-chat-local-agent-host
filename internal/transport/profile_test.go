package transport

import (
	"strings"
	"testing"
)

func TestEndpointAcceptsOutboundHTTPS(t *testing.T) {
	endpoint, err := ParseEndpoint("https://agents.example.test:8443/v1/connect")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := endpoint.URL()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := parsed.Host, "agents.example.test:8443"; got != want {
		t.Fatalf("host = %q, want %q", got, want)
	}
}

func TestEndpointRejectsUnsafeOrNonHTTPSValues(t *testing.T) {
	invalid := []string{
		"",
		" https://agents.example.test/connect",
		"https://agents.example.test/connect ",
		"http://agents.example.test/connect",
		"wss://agents.example.test/connect",
		"/relative/connect",
		"https://user:password@agents.example.test/connect",
		"https://agents.example.test/connect?token=secret",
		"https://agents.example.test/connect#fragment",
		"https://agents.example.test:0/connect",
		"https://agents.example.test:65536/connect",
		"https://agents.example.test/a/../connect",
		"https://agents.example.test/a/%2e%2e/connect",
		"https://agents.example.test/a/.%2e/connect",
		"https://",
		strings.Repeat("a", maxEndpointLength+1),
	}
	for _, value := range invalid {
		t.Run(value, func(t *testing.T) {
			if _, err := ParseEndpoint(value); err == nil {
				t.Fatalf("ParseEndpoint(%q) unexpectedly succeeded", value)
			}
		})
	}
}

func TestEndpointUnmarshalDoesNotReplaceValueOnError(t *testing.T) {
	endpoint := Endpoint("https://agents.example.test/connect")
	if err := endpoint.UnmarshalText([]byte("http://agents.example.test/connect")); err == nil {
		t.Fatal("expected insecure endpoint to be rejected")
	}
	if endpoint != "https://agents.example.test/connect" {
		t.Fatalf("endpoint changed after failed decode: %q", endpoint)
	}
}

func TestClusterProfileValidation(t *testing.T) {
	profile := validClusterProfile(t)
	if err := profile.Validate(); err != nil {
		t.Fatalf("valid profile rejected: %v", err)
	}

	tests := map[string]func(*ClusterProfile){
		"cluster ID":     func(profile *ClusterProfile) { profile.ID = "INVALID" },
		"control plane":  func(profile *ClusterProfile) { profile.ControlPlane = "http://cluster.example.test" },
		"transport name": func(profile *ClusterProfile) { profile.Connector.Transport = "bad_name" },
		"connector target": func(profile *ClusterProfile) {
			profile.Connector.Endpoint = "https://user:pass@cluster.example.test/connect"
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			candidate := profile
			mutate(&candidate)
			if err := candidate.Validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func validClusterProfile(t *testing.T) ClusterProfile {
	t.Helper()
	id, err := ParseClusterID("cluster-1")
	if err != nil {
		t.Fatal(err)
	}
	controlPlane, err := ParseEndpoint("https://cluster.example.test/api")
	if err != nil {
		t.Fatal(err)
	}
	connectorEndpoint, err := ParseEndpoint("https://gateway.example.test/v1/connect")
	if err != nil {
		t.Fatal(err)
	}
	return ClusterProfile{
		ID:           id,
		ControlPlane: controlPlane,
		Connector: ConnectorProfile{
			Transport: TransportReverseHTTPS,
			Endpoint:  connectorEndpoint,
		},
	}
}
