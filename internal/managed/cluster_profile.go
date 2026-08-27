package managed

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/transport"
)

const (
	ClusterProfileVersionV1 = "v1"

	ClusterTrustSystemRoots ClusterTrustMode = "system-roots"
	ClusterTrustInlineCA    ClusterTrustMode = "inline-ca"

	maxClusterProfileBytes  = 1 << 20
	maxCABundleCertificates = 256
)

// ClusterTrustMode identifies the one trust source accepted for a broker TLS
// connection. There is deliberately no insecure or skip-verification mode.
type ClusterTrustMode string

// ClusterProfile is a normalized, owner-trusted description of one remote
// managed cluster. Its fields are private so callers cannot mutate a profile
// without changing its canonical revision.
type ClusterProfile struct {
	version        string
	id             string
	brokerEndpoint string
	tls            ClusterTLS
	canonicalJSON  []byte
	revision       string
}

// ClusterTLS is a defensively owned TLS trust definition. Inline CA bytes are
// exposed only through CABundlePEM, which returns a copy.
type ClusterTLS struct {
	trustMode  ClusterTrustMode
	serverName string
	caBundle   []byte
}

// LoadClusterProfile reads one explicitly selected owner-only trust profile.
// It performs no environment, home-directory, or Cloudflare discovery.
func LoadClusterProfile(profilePath string) (ClusterProfile, error) {
	raw, err := readStableOwnerFile(profilePath, "managed cluster profile", maxClusterProfileBytes)
	if err != nil {
		return ClusterProfile{}, err
	}
	return DecodeClusterProfile(raw)
}

// DecodeClusterProfile validates and normalizes a strict ClusterProfile v1.
func DecodeClusterProfile(raw []byte) (ClusterProfile, error) {
	if len(raw) > maxClusterProfileBytes {
		return ClusterProfile{}, fmt.Errorf("managed cluster profile exceeds %d bytes", maxClusterProfileBytes)
	}
	if !utf8.Valid(raw) {
		return ClusterProfile{}, fmt.Errorf("managed cluster profile is not valid UTF-8")
	}
	if err := rejectInvalidUnicodeEscapes(raw); err != nil {
		return ClusterProfile{}, fmt.Errorf("managed cluster profile contains invalid Unicode: %w", err)
	}
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return ClusterProfile{}, fmt.Errorf("managed cluster profile contains invalid JSON: %w", err)
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return ClusterProfile{}, fmt.Errorf("decode managed cluster profile: %w", err)
	}
	if err := requireExactKeys(top, "version", "id", "brokerEndpoint", "tls"); err != nil {
		return ClusterProfile{}, fmt.Errorf("managed cluster profile %w", err)
	}

	var version, id, endpoint string
	if err := json.Unmarshal(top["version"], &version); err != nil || version != ClusterProfileVersionV1 {
		return ClusterProfile{}, fmt.Errorf("managed cluster profile version must be %q", ClusterProfileVersionV1)
	}
	if err := json.Unmarshal(top["id"], &id); err != nil {
		return ClusterProfile{}, fmt.Errorf("managed cluster profile ID must be a string")
	}
	parsedID, err := transport.ParseClusterID(id)
	if err != nil {
		return ClusterProfile{}, fmt.Errorf("managed cluster profile ID: %w", err)
	}
	if err := json.Unmarshal(top["brokerEndpoint"], &endpoint); err != nil {
		return ClusterProfile{}, fmt.Errorf("managed cluster profile broker endpoint must be a string")
	}
	normalizedEndpoint, err := normalizeBrokerEndpoint(endpoint)
	if err != nil {
		return ClusterProfile{}, fmt.Errorf("managed cluster profile broker endpoint is invalid: %w", err)
	}
	tlsConfig, err := decodeClusterTLS(top["tls"])
	if err != nil {
		return ClusterProfile{}, err
	}

	canonical, err := encodeCanonicalClusterProfile(
		ClusterProfileVersionV1,
		parsedID.String(),
		normalizedEndpoint,
		tlsConfig,
	)
	if err != nil {
		return ClusterProfile{}, fmt.Errorf("encode canonical managed cluster profile: %w", err)
	}
	digest := sha256.Sum256(canonical)
	return ClusterProfile{
		version:        ClusterProfileVersionV1,
		id:             parsedID.String(),
		brokerEndpoint: normalizedEndpoint,
		tls:            cloneClusterTLS(tlsConfig),
		canonicalJSON:  append([]byte(nil), canonical...),
		revision:       "sha256:" + hex.EncodeToString(digest[:]),
	}, nil
}

// Version returns the normalized schema version.
func (profile ClusterProfile) Version() string { return profile.version }

// ID returns the stable non-secret cluster profile identifier.
func (profile ClusterProfile) ID() string { return profile.id }

// BrokerEndpoint returns the normalized broker endpoint. Callers must avoid
// logging it because it may reveal private network topology.
func (profile ClusterProfile) BrokerEndpoint() string { return profile.brokerEndpoint }

// TLS returns a defensively owned TLS definition.
func (profile ClusterProfile) TLS() ClusterTLS { return cloneClusterTLS(profile.tls) }

// CanonicalJSON returns an owned copy of the normalized profile document.
func (profile ClusterProfile) CanonicalJSON() []byte {
	return append([]byte(nil), profile.canonicalJSON...)
}

// Revision returns the deterministic digest of CanonicalJSON.
func (profile ClusterProfile) Revision() string { return profile.revision }

// Format prevents accidental endpoint or inline CA disclosure through fmt.
func (profile ClusterProfile) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed cluster profile [endpoint and trust material redacted]")
}

// MarshalJSON forces callers to make trust-material export explicit through
// CanonicalJSON rather than accidentally serializing a profile in logs.
func (profile ClusterProfile) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("managed cluster profile cannot be JSON encoded; use CanonicalJSON explicitly")
}

// UnmarshalJSON keeps strict decoding behind DecodeClusterProfile.
func (profile *ClusterProfile) UnmarshalJSON(_ []byte) error {
	return fmt.Errorf("managed cluster profile cannot be JSON decoded; use DecodeClusterProfile")
}

// TrustMode returns the explicit trust source.
func (tls ClusterTLS) TrustMode() ClusterTrustMode { return tls.trustMode }

// ServerName returns the normalized optional TLS server-name override.
func (tls ClusterTLS) ServerName() string { return tls.serverName }

// CABundlePEM returns an owned canonical PEM bundle for inline-ca mode and nil
// for system-roots mode.
func (tls ClusterTLS) CABundlePEM() []byte { return append([]byte(nil), tls.caBundle...) }

// Format prevents accidental server-name or inline CA disclosure through fmt.
func (tls ClusterTLS) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed cluster TLS [trust material redacted]")
}

// MarshalJSON prevents implicit serialization of inline CA material.
func (tls ClusterTLS) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("managed cluster TLS cannot be JSON encoded")
}

// UnmarshalJSON keeps strict TLS decoding inside DecodeClusterProfile.
func (tls *ClusterTLS) UnmarshalJSON(_ []byte) error {
	return fmt.Errorf("managed cluster TLS cannot be JSON decoded outside DecodeClusterProfile")
}

func decodeClusterTLS(raw json.RawMessage) (ClusterTLS, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return ClusterTLS{}, fmt.Errorf("managed cluster profile TLS must be an object")
	}
	trustRaw, exists := fields["trustMode"]
	if !exists {
		return ClusterTLS{}, fmt.Errorf("managed cluster profile TLS field %q is required", "trustMode")
	}
	var trustMode ClusterTrustMode
	if err := json.Unmarshal(trustRaw, &trustMode); err != nil {
		return ClusterTLS{}, fmt.Errorf("managed cluster profile TLS trust mode must be a string")
	}

	serverName := ""
	if serverNameRaw, exists := fields["serverName"]; exists {
		if err := json.Unmarshal(serverNameRaw, &serverName); err != nil || serverName == "" {
			return ClusterTLS{}, fmt.Errorf("managed cluster profile TLS server name must be a non-empty string when present")
		}
		normalized, err := normalizeTLSServerName(serverName)
		if err != nil {
			return ClusterTLS{}, fmt.Errorf("managed cluster profile TLS server name is invalid")
		}
		serverName = normalized
	}

	switch trustMode {
	case ClusterTrustSystemRoots:
		if err := requireOnlyKeys(fields, []string{"trustMode"}, "serverName"); err != nil {
			return ClusterTLS{}, fmt.Errorf("managed cluster profile TLS system-roots mode %w", err)
		}
		return ClusterTLS{trustMode: trustMode, serverName: serverName}, nil
	case ClusterTrustInlineCA:
		if err := requireOnlyKeys(fields, []string{"trustMode", "caBundlePem"}, "serverName"); err != nil {
			return ClusterTLS{}, fmt.Errorf("managed cluster profile TLS inline-ca mode %w", err)
		}
		var bundle string
		if err := json.Unmarshal(fields["caBundlePem"], &bundle); err != nil {
			return ClusterTLS{}, fmt.Errorf("managed cluster profile TLS CA bundle must be a string")
		}
		canonicalBundle, err := normalizeCABundle([]byte(bundle))
		if err != nil {
			return ClusterTLS{}, fmt.Errorf("managed cluster profile TLS CA bundle is invalid: %w", err)
		}
		return ClusterTLS{trustMode: trustMode, serverName: serverName, caBundle: canonicalBundle}, nil
	default:
		return ClusterTLS{}, fmt.Errorf("managed cluster profile TLS trust mode must be %q or %q", ClusterTrustSystemRoots, ClusterTrustInlineCA)
	}
}

func requireOnlyKeys(object map[string]json.RawMessage, required []string, optional ...string) error {
	allowed := make(map[string]struct{}, len(required)+len(optional))
	for _, key := range required {
		if _, exists := object[key]; !exists {
			return fmt.Errorf("field %q is required", key)
		}
		allowed[key] = struct{}{}
	}
	for _, key := range optional {
		allowed[key] = struct{}{}
	}
	for key := range object {
		if _, ok := allowed[key]; !ok {
			return fmt.Errorf("contains an undocumented field")
		}
	}
	return nil
}

func normalizeBrokerEndpoint(value string) (string, error) {
	if value == "" || strings.TrimSpace(value) != value || !isASCII(value) {
		return "", fmt.Errorf("must be an ASCII https URL")
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Opaque != "" || !strings.EqualFold(parsed.Scheme, "https") {
		return "", fmt.Errorf("must use https")
	}
	if parsed.User != nil {
		return "", fmt.Errorf("must not contain user information")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || strings.Contains(value, "?") {
		return "", fmt.Errorf("must not contain a query")
	}
	if parsed.Fragment != "" || strings.Contains(value, "#") {
		return "", fmt.Errorf("must not contain a fragment")
	}
	if parsed.Path != "" || parsed.RawPath != "" {
		return "", fmt.Errorf("must not contain a path")
	}
	if parsed.Host == "" || strings.Contains(parsed.Host, "%") || strings.HasSuffix(parsed.Host, ":") {
		return "", fmt.Errorf("must contain an unambiguous host")
	}
	host := parsed.Hostname()
	if host == "" {
		return "", fmt.Errorf("must contain a host")
	}
	normalizedHost, ip, err := normalizeNetworkHost(host)
	if err != nil {
		return "", err
	}
	if ip != nil && ip.To4() == nil && !strings.HasPrefix(parsed.Host, "[") {
		return "", fmt.Errorf("IPv6 hosts must use brackets")
	}

	port := parsed.Port()
	if port != "" {
		portNumber, err := strconv.Atoi(port)
		if err != nil || portNumber < 1 || portNumber > 65535 || strconv.Itoa(portNumber) != port {
			return "", fmt.Errorf("port must be canonical decimal between 1 and 65535")
		}
		if portNumber == 443 {
			port = ""
		}
	}
	authority := normalizedHost
	if ip != nil && ip.To4() == nil {
		authority = "[" + normalizedHost + "]"
	}
	if port != "" {
		authority = net.JoinHostPort(normalizedHost, port)
	}
	return "https://" + authority, nil
}

func normalizeNetworkHost(value string) (string, net.IP, error) {
	if value == "" || !isASCII(value) || strings.Contains(value, "%") {
		return "", nil, fmt.Errorf("host must be an ASCII DNS name or IP address without a zone")
	}
	if parsedIP := net.ParseIP(value); parsedIP != nil {
		if ipv4 := parsedIP.To4(); ipv4 != nil {
			return ipv4.String(), ipv4, nil
		}
		return parsedIP.String(), parsedIP, nil
	}
	if allDigitsAndDots(value) {
		return "", nil, fmt.Errorf("host resembles a non-canonical IP address")
	}
	normalized, err := normalizeDNSName(value)
	if err != nil {
		return "", nil, err
	}
	return normalized, nil, nil
}

func normalizeTLSServerName(value string) (string, error) {
	if value == "" || strings.TrimSpace(value) != value || !isASCII(value) || strings.ContainsAny(value, ":/%[]") {
		return "", fmt.Errorf("must be an ASCII DNS name")
	}
	if net.ParseIP(value) != nil || allDigitsAndDots(value) {
		return "", fmt.Errorf("must be a DNS name")
	}
	return normalizeDNSName(value)
}

func normalizeDNSName(value string) (string, error) {
	value = strings.ToLower(value)
	if strings.HasSuffix(value, ".") {
		value = strings.TrimSuffix(value, ".")
	}
	if value == "" || len(value) > 253 {
		return "", fmt.Errorf("DNS name length is invalid")
	}
	for _, label := range strings.Split(value, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("DNS label is invalid")
		}
		for _, character := range []byte(label) {
			if (character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') || character == '-' {
				continue
			}
			return "", fmt.Errorf("DNS label is invalid")
		}
	}
	return value, nil
}

func normalizeCABundle(raw []byte) ([]byte, error) {
	remaining := bytes.TrimSpace(raw)
	if len(remaining) == 0 {
		return nil, fmt.Errorf("must contain at least one CA certificate")
	}
	certificates := make([][]byte, 0, 4)
	seen := make(map[[sha256.Size]byte]struct{})
	for len(remaining) != 0 {
		if len(certificates) == maxCABundleCertificates {
			return nil, fmt.Errorf("contains too many certificates")
		}
		if !bytes.HasPrefix(remaining, []byte("-----BEGIN CERTIFICATE-----")) {
			return nil, fmt.Errorf("must contain only CERTIFICATE PEM blocks")
		}
		block, rest := pem.Decode(remaining)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			return nil, fmt.Errorf("must contain only canonical CERTIFICATE PEM blocks")
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !certificate.BasicConstraintsValid || !certificate.IsCA {
			return nil, fmt.Errorf("contains a certificate that is not a valid CA")
		}
		digest := sha256.Sum256(certificate.Raw)
		if _, duplicate := seen[digest]; duplicate {
			return nil, fmt.Errorf("contains a duplicate CA certificate")
		}
		seen[digest] = struct{}{}
		certificates = append(certificates, append([]byte(nil), certificate.Raw...))
		remaining = bytes.TrimSpace(rest)
	}
	if len(certificates) == 0 {
		return nil, fmt.Errorf("must contain at least one CA certificate")
	}
	sort.Slice(certificates, func(left, right int) bool {
		return bytes.Compare(certificates[left], certificates[right]) < 0
	})
	canonical := make([]byte, 0, len(raw))
	for _, certificate := range certificates {
		canonical = append(canonical, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate})...)
	}
	return canonical, nil
}

func encodeCanonicalClusterProfile(version, id, endpoint string, tls ClusterTLS) ([]byte, error) {
	type canonicalTLS struct {
		TrustMode   ClusterTrustMode `json:"trustMode"`
		CABundlePEM string           `json:"caBundlePem,omitempty"`
		ServerName  string           `json:"serverName,omitempty"`
	}
	type canonicalProfile struct {
		Version        string       `json:"version"`
		ID             string       `json:"id"`
		BrokerEndpoint string       `json:"brokerEndpoint"`
		TLS            canonicalTLS `json:"tls"`
	}
	return json.Marshal(canonicalProfile{
		Version:        version,
		ID:             id,
		BrokerEndpoint: endpoint,
		TLS: canonicalTLS{
			TrustMode:   tls.trustMode,
			CABundlePEM: string(tls.caBundle),
			ServerName:  tls.serverName,
		},
	})
}

func cloneClusterTLS(source ClusterTLS) ClusterTLS {
	return ClusterTLS{
		trustMode:  source.trustMode,
		serverName: source.serverName,
		caBundle:   append([]byte(nil), source.caBundle...),
	}
}

func isASCII(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] > 0x7f || value[index] == 0 {
			return false
		}
	}
	return true
}

func allDigitsAndDots(value string) bool {
	for _, character := range []byte(value) {
		if (character < '0' || character > '9') && character != '.' {
			return false
		}
	}
	return value != ""
}

func validateClusterProfileRevision(revision string) error {
	const prefix = "sha256:"
	if len(revision) != len(prefix)+sha256.Size*2 || !strings.HasPrefix(revision, prefix) {
		return fmt.Errorf("managed cluster profile revision must be sha256 followed by 64 lowercase hexadecimal characters")
	}
	for _, character := range []byte(revision[len(prefix):]) {
		if (character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') {
			continue
		}
		return fmt.Errorf("managed cluster profile revision must be sha256 followed by 64 lowercase hexadecimal characters")
	}
	return nil
}

var (
	_ fmt.Formatter    = ClusterProfile{}
	_ json.Marshaler   = ClusterProfile{}
	_ json.Unmarshaler = (*ClusterProfile)(nil)
	_ fmt.Formatter    = ClusterTLS{}
	_ json.Marshaler   = ClusterTLS{}
	_ json.Unmarshaler = (*ClusterTLS)(nil)
)
