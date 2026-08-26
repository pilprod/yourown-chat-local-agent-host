package transport

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

const maxEndpointLength = 2048

// TransportName identifies a connector implementation registered by the local
// Agent Host. Names are deliberately provider- and cluster-neutral.
type TransportName string

// TransportReverseHTTPS is the standard outbound HTTPS reverse connector.
const TransportReverseHTTPS TransportName = "reverse-https"

// ParseTransportName validates and returns a TransportName.
func ParseTransportName(value string) (TransportName, error) {
	if err := validateIdentifier("transport name", value); err != nil {
		return "", err
	}
	return TransportName(value), nil
}

// String returns the transport name.
func (name TransportName) String() string { return string(name) }

// Validate checks that name is safe for use as a local registry key.
func (name TransportName) Validate() error {
	return validateIdentifier("transport name", string(name))
}

// MarshalText validates name before serializing it.
func (name TransportName) MarshalText() ([]byte, error) {
	if err := name.Validate(); err != nil {
		return nil, err
	}
	return []byte(name), nil
}

// UnmarshalText validates text before replacing name.
func (name *TransportName) UnmarshalText(text []byte) error {
	parsed, err := ParseTransportName(string(text))
	if err != nil {
		return err
	}
	*name = parsed
	return nil
}

// Endpoint is a non-secret, cluster-owned outbound HTTPS endpoint. Static
// profile endpoints cannot contain user information, query parameters, or a
// fragment so credentials cannot accidentally be embedded in the profile URL.
type Endpoint string

// ParseEndpoint validates and returns an outbound HTTPS endpoint.
func ParseEndpoint(value string) (Endpoint, error) {
	endpoint := Endpoint(value)
	if err := endpoint.Validate(); err != nil {
		return "", err
	}
	return endpoint, nil
}

// String returns the serialized endpoint.
func (endpoint Endpoint) String() string { return string(endpoint) }

// URL validates endpoint and returns a newly parsed URL owned by the caller.
func (endpoint Endpoint) URL() (*url.URL, error) {
	if err := endpoint.Validate(); err != nil {
		return nil, err
	}
	return url.Parse(endpoint.String())
}

// Validate checks that endpoint is an absolute HTTPS URL without embedded
// credentials or request-specific state.
func (endpoint Endpoint) Validate() error {
	raw := endpoint.String()
	if raw == "" {
		return fmt.Errorf("endpoint is required")
	}
	if raw != strings.TrimSpace(raw) {
		return fmt.Errorf("endpoint must not contain surrounding whitespace")
	}
	if len(raw) > maxEndpointLength {
		return fmt.Errorf("endpoint exceeds %d bytes", maxEndpointLength)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse endpoint: %w", err)
	}
	if parsed.Scheme != "https" || !parsed.IsAbs() || parsed.Opaque != "" || parsed.Host == "" || parsed.Hostname() == "" {
		return fmt.Errorf("endpoint must be an absolute HTTPS URL")
	}
	if parsed.User != nil {
		return fmt.Errorf("endpoint must not contain user information")
	}
	if parsed.RawQuery != "" {
		return fmt.Errorf("endpoint must not contain query parameters")
	}
	if parsed.Fragment != "" || parsed.RawFragment != "" {
		return fmt.Errorf("endpoint must not contain a fragment")
	}
	if port := parsed.Port(); port != "" {
		number, parseErr := strconv.Atoi(port)
		if parseErr != nil || number < 1 || number > 65535 {
			return fmt.Errorf("endpoint contains an invalid port")
		}
	}
	for _, candidatePath := range []string{parsed.Path, parsed.EscapedPath()} {
		for _, segment := range strings.Split(candidatePath, "/") {
			if segment == "." || segment == ".." || strings.EqualFold(segment, "%2e") || strings.EqualFold(segment, "%2e%2e") {
				return fmt.Errorf("endpoint path must not contain dot segments")
			}
		}
	}
	return nil
}

// MarshalText validates endpoint before serializing it.
func (endpoint Endpoint) MarshalText() ([]byte, error) {
	if err := endpoint.Validate(); err != nil {
		return nil, err
	}
	return []byte(endpoint), nil
}

// UnmarshalText validates text before replacing endpoint.
func (endpoint *Endpoint) UnmarshalText(text []byte) error {
	parsed, err := ParseEndpoint(string(text))
	if err != nil {
		return err
	}
	*endpoint = parsed
	return nil
}

// ConnectorProfile selects a transport and its cluster-owned outbound target.
// It contains no authentication material.
type ConnectorProfile struct {
	Transport TransportName
	Endpoint  Endpoint
}

// Validate checks the connector profile.
func (profile ConnectorProfile) Validate() error {
	if err := profile.Transport.Validate(); err != nil {
		return fmt.Errorf("transport: %w", err)
	}
	if err := profile.Endpoint.Validate(); err != nil {
		return fmt.Errorf("endpoint: %w", err)
	}
	return nil
}

// ClusterProfile contains only stable cluster identity and cluster-owned
// outbound endpoints. ControlPlane is used for enrollment and management;
// Connector is used for the long-lived reverse connection.
type ClusterProfile struct {
	ID           ClusterID
	ControlPlane Endpoint
	Connector    ConnectorProfile
}

// Validate checks every field in the cluster profile.
func (profile ClusterProfile) Validate() error {
	if err := profile.ID.Validate(); err != nil {
		return fmt.Errorf("id: %w", err)
	}
	if err := profile.ControlPlane.Validate(); err != nil {
		return fmt.Errorf("control plane: %w", err)
	}
	if err := profile.Connector.Validate(); err != nil {
		return fmt.Errorf("connector: %w", err)
	}
	return nil
}
