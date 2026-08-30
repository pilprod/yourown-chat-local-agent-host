package managed

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDecodeClusterProfileCanonicalizesAndOwnsSystemTrust(t *testing.T) {
	raw := clusterProfileJSON(t, "cluster-01", "HTTPS://Broker.Example.COM.:443", map[string]any{
		"trustMode":  "system-roots",
		"serverName": "TLS.Example.COM.",
	})
	profile, err := DecodeClusterProfile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if profile.Version() != ClusterProfileVersionV1 || profile.ID() != "cluster-01" {
		t.Fatalf("profile identity = %q %q", profile.Version(), profile.ID())
	}
	if profile.BrokerEndpoint() != "https://broker.example.com" {
		t.Fatalf("BrokerEndpoint() = %q", profile.BrokerEndpoint())
	}
	tls := profile.TLS()
	if tls.TrustMode() != ClusterTrustSystemRoots || tls.ServerName() != "tls.example.com" || tls.CABundlePEM() != nil {
		t.Fatalf("TLS = mode=%q server-name=%q ca=%q", tls.TrustMode(), tls.ServerName(), tls.CABundlePEM())
	}
	wantCanonical := `{"version":"v1","id":"cluster-01","brokerEndpoint":"https://broker.example.com","tls":{"trustMode":"system-roots","serverName":"tls.example.com"}}`
	if got := string(profile.CanonicalJSON()); got != wantCanonical {
		t.Fatalf("CanonicalJSON() = %q, want %q", got, wantCanonical)
	}
	if err := validateClusterProfileRevision(profile.Revision()); err != nil {
		t.Fatalf("Revision() = %q: %v", profile.Revision(), err)
	}

	canonicalCopy := profile.CanonicalJSON()
	canonicalCopy[0] = '['
	if string(profile.CanonicalJSON()) != wantCanonical {
		t.Fatal("CanonicalJSON returned shared mutable storage")
	}
	for _, formatted := range []string{fmt.Sprintf("%v", profile), fmt.Sprintf("%#v", profile), fmt.Sprintf("%+v", tls)} {
		if strings.Contains(formatted, "broker.example.com") || strings.Contains(formatted, "tls.example.com") || !strings.Contains(formatted, "redacted") {
			t.Fatalf("format exposed profile topology or trust material: %q", formatted)
		}
	}
	if _, err := json.Marshal(profile); err == nil || !strings.Contains(err.Error(), "CanonicalJSON") {
		t.Fatalf("json.Marshal(profile) error = %v", err)
	}
	if _, err := json.Marshal(tls); err == nil || !strings.Contains(err.Error(), "cannot be JSON encoded") {
		t.Fatalf("json.Marshal(TLS) error = %v", err)
	}
}

func TestDecodeClusterProfileCanonicalizesAndOwnsInlineCA(t *testing.T) {
	firstCA := clusterTestCertificate(t, 1, true)
	secondCA := clusterTestCertificate(t, 2, true)
	bundle := append(append([]byte(" \n"), secondCA...), firstCA...)
	raw := clusterProfileJSON(t, "cluster-01", "https://[2001:0db8:0:0:0:0:0:1]:8443", map[string]any{
		"trustMode":   "inline-ca",
		"caBundlePem": string(bundle),
	})
	profile, err := DecodeClusterProfile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if profile.BrokerEndpoint() != "https://[2001:db8::1]:8443" {
		t.Fatalf("BrokerEndpoint() = %q", profile.BrokerEndpoint())
	}
	tls := profile.TLS()
	if tls.TrustMode() != ClusterTrustInlineCA || tls.ServerName() != "" {
		t.Fatalf("TLS = mode=%q server-name=%q", tls.TrustMode(), tls.ServerName())
	}
	owned := tls.CABundlePEM()
	if len(owned) == 0 || bytes.Contains(owned, []byte(" \n")) {
		t.Fatalf("CABundlePEM() was not canonicalized: %q", owned)
	}
	before := append([]byte(nil), owned...)
	owned[0] = 'X'
	if got := profile.TLS().CABundlePEM(); !bytes.Equal(got, before) {
		t.Fatal("TLS or CABundlePEM returned shared mutable storage")
	}

	reordered := clusterProfileJSON(t, "cluster-01", "https://[2001:db8::1]:8443", map[string]any{
		"caBundlePem": string(append(append([]byte(nil), firstCA...), secondCA...)),
		"trustMode":   "inline-ca",
	})
	same, err := DecodeClusterProfile(reordered)
	if err != nil {
		t.Fatal(err)
	}
	if same.Revision() != profile.Revision() || !bytes.Equal(same.CanonicalJSON(), profile.CanonicalJSON()) {
		t.Fatal("semantically identical CA bundles did not have a stable canonical revision")
	}
}

func TestClusterProfileRevisionChangesWithTrustedConnection(t *testing.T) {
	base, err := DecodeClusterProfile(clusterProfileJSON(t, "cluster-01", "https://broker.example.com", map[string]any{"trustMode": "system-roots"}))
	if err != nil {
		t.Fatal(err)
	}
	changes := [][]byte{
		clusterProfileJSON(t, "cluster-01", "https://broker.example.com:8443", map[string]any{"trustMode": "system-roots"}),
		clusterProfileJSON(t, "cluster-01", "https://broker.example.com", map[string]any{"trustMode": "system-roots", "serverName": "tls.example.com"}),
		clusterProfileJSON(t, "cluster-01", "https://broker.example.com", map[string]any{"trustMode": "inline-ca", "caBundlePem": string(clusterTestCertificate(t, 3, true))}),
		clusterProfileJSON(t, "cluster-02", "https://broker.example.com", map[string]any{"trustMode": "system-roots"}),
	}
	for index, raw := range changes {
		changed, err := DecodeClusterProfile(raw)
		if err != nil {
			t.Fatalf("change %d: %v", index, err)
		}
		if changed.Revision() == base.Revision() {
			t.Fatalf("change %d did not alter revision", index)
		}
	}

	canonical, err := DecodeClusterProfile(clusterProfileJSON(t, "cluster-01", "https://broker.example.com:443", map[string]any{"trustMode": "system-roots"}))
	if err != nil {
		t.Fatal(err)
	}
	if canonical.Revision() != base.Revision() {
		t.Fatal("default port normalization changed revision")
	}
	inlineFirst, err := DecodeClusterProfile(clusterProfileJSON(t, "cluster-01", "https://broker.example.com", map[string]any{"trustMode": "inline-ca", "caBundlePem": string(clusterTestCertificate(t, 31, true))}))
	if err != nil {
		t.Fatal(err)
	}
	inlineSecond, err := DecodeClusterProfile(clusterProfileJSON(t, "cluster-01", "https://broker.example.com", map[string]any{"trustMode": "inline-ca", "caBundlePem": string(clusterTestCertificate(t, 32, true))}))
	if err != nil {
		t.Fatal(err)
	}
	if inlineFirst.Revision() == inlineSecond.Revision() {
		t.Fatal("changing the inline CA did not alter revision")
	}
}

func TestDecodeClusterProfileRejectsUnknownDuplicateAndInvalidTLS(t *testing.T) {
	ca := string(clusterTestCertificate(t, 4, true))
	leaf := string(clusterTestCertificate(t, 5, false))
	base := `{"version":"v1","id":"cluster-01","brokerEndpoint":"https://broker.example.com","tls":{"trustMode":"system-roots"}}`
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "unknown top field", raw: strings.Replace(base, `"tls":`, `"credential":"hidden","tls":`, 1), want: "documented fields"},
		{name: "duplicate top field", raw: strings.Replace(base, `"id":"cluster-01"`, `"id":"cluster-01","id":"cluster-02"`, 1), want: "duplicate JSON object key"},
		{name: "duplicate TLS field", raw: strings.Replace(base, `"trustMode":"system-roots"`, `"trustMode":"system-roots","trustMode":"inline-ca"`, 1), want: "duplicate JSON object key"},
		{name: "old version", raw: strings.Replace(base, `"v1"`, `"v0"`, 1), want: "version must be"},
		{name: "unknown trust", raw: strings.Replace(base, `"system-roots"`, `"insecure"`, 1), want: "trust mode"},
		{name: "system with CA", raw: strings.Replace(base, `"trustMode":"system-roots"`, `"trustMode":"system-roots","caBundlePem":`+mustJSONString(t, ca), 1), want: "undocumented field"},
		{name: "inline missing CA", raw: strings.Replace(base, `"system-roots"`, `"inline-ca"`, 1), want: "caBundlePem"},
		{name: "inline empty CA", raw: strings.Replace(base, `"trustMode":"system-roots"`, `"trustMode":"inline-ca","caBundlePem":""`, 1), want: "at least one CA"},
		{name: "inline invalid PEM", raw: strings.Replace(base, `"trustMode":"system-roots"`, `"trustMode":"inline-ca","caBundlePem":"not-a-certificate"`, 1), want: "CERTIFICATE PEM"},
		{name: "inline leaf", raw: strings.Replace(base, `"trustMode":"system-roots"`, `"trustMode":"inline-ca","caBundlePem":`+mustJSONString(t, leaf), 1), want: "not a valid CA"},
		{name: "empty SNI", raw: strings.Replace(base, `"trustMode":"system-roots"`, `"trustMode":"system-roots","serverName":""`, 1), want: "non-empty"},
		{name: "IP SNI", raw: strings.Replace(base, `"trustMode":"system-roots"`, `"trustMode":"system-roots","serverName":"127.0.0.1"`, 1), want: "server name is invalid"},
		{name: "unknown TLS field", raw: strings.Replace(base, `"trustMode":"system-roots"`, `"trustMode":"system-roots","headers":{}`, 1), want: "undocumented field"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			profile, err := DecodeClusterProfile([]byte(test.raw))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("DecodeClusterProfile() = %v, error %v; want containing %q", profile, err, test.want)
			}
			if strings.Contains(err.Error(), "hidden") || strings.Contains(err.Error(), "not-a-certificate") || strings.Contains(err.Error(), "BEGIN CERTIFICATE") {
				t.Fatalf("error exposed input material: %v", err)
			}
		})
	}
}

func TestDecodeClusterProfileRejectsUnsafeBrokerEndpoints(t *testing.T) {
	tests := []string{
		"http://broker.example.com",
		"https://user:password@broker.example.com",
		"https://broker.example.com?token=hidden",
		"https://broker.example.com#hidden",
		"https://broker.example.com/",
		"https://bröker.example.com",
		"https://[fe80::1%25en0]",
		"https://127.1",
		"https://broker.example.com:0443",
		"https://broker.example.com:",
		"https:///broker.example.com",
	}
	for _, endpoint := range tests {
		t.Run(endpoint, func(t *testing.T) {
			profile, err := DecodeClusterProfile(clusterProfileJSON(t, "cluster-01", endpoint, map[string]any{"trustMode": "system-roots"}))
			if err == nil {
				t.Fatalf("DecodeClusterProfile() accepted %q: %v", endpoint, profile)
			}
			for _, sensitive := range []string{"password", "token=hidden", "#hidden", "bröker", "%25en0"} {
				if strings.Contains(err.Error(), sensitive) {
					t.Fatalf("error exposed endpoint input: %v", err)
				}
			}
		})
	}
}

func TestLoadClusterProfileRequiresPrivateStableRegularFile(t *testing.T) {
	directory := t.TempDir()
	raw := clusterProfileJSON(t, "cluster-01", "https://broker.example.com", map[string]any{"trustMode": "system-roots"})
	path := filepath.Join(directory, "cluster.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadClusterProfile(path)
	if err != nil || loaded.ID() != "cluster-01" {
		t.Fatalf("LoadClusterProfile() = %v, %v", loaded, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClusterProfile(path); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Fatalf("LoadClusterProfile(0644) error = %v", err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "cluster-link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClusterProfile(link); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("LoadClusterProfile(symlink) error = %v", err)
	}
	insecureParent := filepath.Join(directory, "insecure")
	if err := os.Mkdir(insecureParent, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(insecureParent, 0o777); err != nil {
		t.Fatal(err)
	}
	insecurePath := filepath.Join(insecureParent, "cluster.json")
	if err := os.WriteFile(insecurePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClusterProfile(insecurePath); err == nil || !strings.Contains(err.Error(), "parent must not be writable") {
		t.Fatalf("LoadClusterProfile(insecure parent) error = %v", err)
	}
}

func clusterProfileJSON(t *testing.T, id, endpoint string, tls any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"version":        ClusterProfileVersionV1,
		"id":             id,
		"brokerEndpoint": endpoint,
		"tls":            tls,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mustJSONString(t *testing.T, value string) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func clusterTestCertificate(t *testing.T, serial int64, isCA bool) []byte {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: fmt.Sprintf("cluster-test-%d", serial)},
		NotBefore:             time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC),
		BasicConstraintsValid: true,
		IsCA:                  isCA,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	if isCA {
		template.KeyUsage |= x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, publicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
