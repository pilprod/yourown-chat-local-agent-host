package managed

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
)

// BrokerTransportConfig is a credential-free, defensively owned TLS dial
// configuration derived from one validated ClusterProfile. It has no
// Cloudflare-specific behavior and no insecure mode.
type BrokerTransportConfig struct {
	target     string
	serverName string
	trustMode  ClusterTrustMode
	caBundle   []byte
}

// NewBrokerTransportConfig converts an owner-trusted ClusterProfile into the
// exact authority and TLS identity used by the gRPC Broker adapter.
func NewBrokerTransportConfig(profile ClusterProfile) (BrokerTransportConfig, error) {
	if !validClusterProfileValue(profile) {
		return BrokerTransportConfig{}, fmt.Errorf("managed cluster profile value is invalid")
	}
	parsed, err := url.Parse(profile.brokerEndpoint)
	if err != nil {
		return BrokerTransportConfig{}, fmt.Errorf("managed cluster profile value is invalid")
	}
	host := parsed.Hostname()
	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	serverName := profile.tls.serverName
	if serverName == "" {
		serverName = host
	}
	return BrokerTransportConfig{
		target:     net.JoinHostPort(host, port),
		serverName: serverName,
		trustMode:  profile.tls.trustMode,
		caBundle:   append([]byte(nil), profile.tls.caBundle...),
	}, nil
}

// Target returns the host:port authority for gRPC. It may reveal private
// topology and must not be logged.
func (config BrokerTransportConfig) Target() string { return config.target }

// Authority returns the verified DNS identity used as HTTP/2 :authority. It
// deliberately matches TLS ServerName so an IP or private endpoint with an
// explicit gateway name cannot verify one host while being routed as another.
// Like Target, it may reveal private topology and must not be logged.
func (config BrokerTransportConfig) Authority() string { return config.serverName }

// TLSConfig returns a fresh configuration on every call. The caller may
// mutate it without changing the trusted source configuration.
func (config BrokerTransportConfig) TLSConfig() (*tls.Config, error) {
	if config.target == "" || config.serverName == "" {
		return nil, fmt.Errorf("managed Broker transport configuration is invalid")
	}
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: config.serverName,
	}
	switch config.trustMode {
	case ClusterTrustSystemRoots:
		// A nil RootCAs field asks crypto/x509 for the operating-system roots.
	case ClusterTrustInlineCA:
		roots := x509.NewCertPool()
		if len(config.caBundle) == 0 || !roots.AppendCertsFromPEM(config.caBundle) {
			return nil, fmt.Errorf("managed Broker inline CA configuration is invalid")
		}
		tlsConfig.RootCAs = roots
	default:
		return nil, fmt.Errorf("managed Broker trust mode is invalid")
	}
	return tlsConfig, nil
}

// Format prevents accidental endpoint, SNI, or trust-material disclosure.
func (config BrokerTransportConfig) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed Broker transport [endpoint and trust material redacted]")
}

// MarshalJSON prevents accidental serialization into diagnostics.
func (config BrokerTransportConfig) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("managed Broker transport configuration cannot be JSON encoded")
}

func validClusterProfileValue(profile ClusterProfile) bool {
	if len(profile.canonicalJSON) == 0 {
		return false
	}
	decoded, err := DecodeClusterProfile(profile.canonicalJSON)
	if err != nil {
		return false
	}
	return decoded.version == profile.version &&
		decoded.id == profile.id &&
		decoded.brokerEndpoint == profile.brokerEndpoint &&
		decoded.revision == profile.revision &&
		decoded.tls.trustMode == profile.tls.trustMode &&
		decoded.tls.serverName == profile.tls.serverName &&
		bytes.Equal(decoded.tls.caBundle, profile.tls.caBundle)
}

var _ json.Marshaler = BrokerTransportConfig{}
