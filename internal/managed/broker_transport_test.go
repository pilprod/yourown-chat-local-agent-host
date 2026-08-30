package managed

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestBrokerTransportConfigUsesSystemRootsAndEndpointIdentity(t *testing.T) {
	profile, err := DecodeClusterProfile(clusterProfileJSON(t, "cluster-01", "https://Broker.Example.COM.", map[string]any{
		"trustMode": "system-roots",
	}))
	if err != nil {
		t.Fatal(err)
	}
	transport, err := NewBrokerTransportConfig(profile)
	if err != nil {
		t.Fatalf("NewBrokerTransportConfig() error = %v", err)
	}
	if transport.Target() != "broker.example.com:443" || transport.Authority() != "broker.example.com" {
		t.Fatalf("target = %q authority = %q", transport.Target(), transport.Authority())
	}
	tlsConfig, err := transport.TLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	if tlsConfig.MinVersion != tls.VersionTLS12 || tlsConfig.ServerName != "broker.example.com" || tlsConfig.RootCAs != nil || tlsConfig.InsecureSkipVerify {
		t.Fatalf("TLS config = %#v", tlsConfig)
	}
}

func TestBrokerTransportConfigUsesInlineCAAndExplicitServerName(t *testing.T) {
	ca := string(clusterTestCertificate(t, 71, true))
	profile, err := DecodeClusterProfile(clusterProfileJSON(t, "cluster-01", "https://10.20.30.40:8443", map[string]any{
		"trustMode":   "inline-ca",
		"caBundlePem": ca,
		"serverName":  "broker.private.example.com",
	}))
	if err != nil {
		t.Fatal(err)
	}
	transport, err := NewBrokerTransportConfig(profile)
	if err != nil {
		t.Fatal(err)
	}
	if transport.Target() != "10.20.30.40:8443" || transport.Authority() != "broker.private.example.com" {
		t.Fatalf("target = %q authority = %q", transport.Target(), transport.Authority())
	}
	first, err := transport.TLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	if first.ServerName != "broker.private.example.com" || first.RootCAs == nil || len(first.RootCAs.Subjects()) != 1 || first.InsecureSkipVerify {
		t.Fatalf("TLS config = %#v", first)
	}
	first.ServerName = "mutated.example.com"
	first.RootCAs = nil
	second, err := transport.TLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	if second.ServerName != "broker.private.example.com" || second.RootCAs == nil || len(second.RootCAs.Subjects()) != 1 {
		t.Fatalf("returned TLS config aliases prior mutation: %#v", second)
	}
}

func TestBrokerTransportConfigRejectsInvalidValuesAndRedactsFormatting(t *testing.T) {
	if _, err := NewBrokerTransportConfig(ClusterProfile{}); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("zero profile error = %v", err)
	}
	profile, err := DecodeClusterProfile(clusterProfileJSON(t, "cluster-01", "https://hidden.example.com", map[string]any{
		"trustMode": "system-roots",
	}))
	if err != nil {
		t.Fatal(err)
	}
	transport, err := NewBrokerTransportConfig(profile)
	if err != nil {
		t.Fatal(err)
	}
	for _, output := range []string{fmt.Sprintf("%v", transport), fmt.Sprintf("%+v", transport), fmt.Sprintf("%#v", transport)} {
		if strings.Contains(output, "hidden.example.com") || strings.Contains(output, transport.Target()) || strings.Contains(output, transport.Authority()) {
			t.Fatalf("formatted transport exposes endpoint: %q", output)
		}
	}
	if _, err := json.Marshal(transport); err == nil {
		t.Fatal("json.Marshal(BrokerTransportConfig) succeeded")
	}
}
