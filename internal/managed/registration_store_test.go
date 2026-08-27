package managed

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const testClusterProfileRevision = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestRegistrationStateKeepsCredentialOutsideFormattingAndGenericJSON(t *testing.T) {
	source := registrationTestCredential("refresh-credential-do-not-print")
	want := append([]byte(nil), source...)
	sourcePolicy := slotPolicyForTest("codex-native", 1)
	state, err := NewRegistrationState("registration-01", "cluster-profile-01", testClusterProfileRevision, source, sourcePolicy)
	if err != nil {
		t.Fatal(err)
	}
	source[0] = 'X'
	sourcePolicy.Profiles[0].ID = "mutated-at-source"

	credential, ok := state.RefreshCredential()
	if !ok || !bytes.Equal(credential, want) {
		t.Fatalf("RefreshCredential() = %q, %v", credential, ok)
	}
	credential[0] = 'Y'
	credentialAgain, ok := state.RefreshCredential()
	if !ok || !bytes.Equal(credentialAgain, want) {
		t.Fatal("RefreshCredential returned shared mutable storage")
	}
	zeroSecret(credential)
	zeroSecret(credentialAgain)

	for _, format := range []string{"%s", "%v", "%+v", "%#v", "%q", "%x"} {
		formatted := fmt.Sprintf(format, state)
		if strings.Contains(formatted, string(want)) || !strings.Contains(formatted, "redacted") {
			t.Fatalf("format %q exposed or failed to redact credential: %q", format, formatted)
		}
	}
	if _, err := json.Marshal(state); err == nil || !strings.Contains(err.Error(), "cannot be JSON encoded") {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var decoded RegistrationState
	if err := json.Unmarshal([]byte(`{"RegistrationUID":"registration-01"}`), &decoded); err == nil || !strings.Contains(err.Error(), "cannot be JSON decoded") {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	sharedCopy := state
	secretStorage := state.refreshCredential.bytes
	sharedCopy.Destroy()
	for index, value := range secretStorage {
		if value != 0 {
			t.Fatalf("Destroy left credential byte %d uncleared", index)
		}
	}
	if _, ok := state.RefreshCredential(); ok || !state.Revoked() {
		t.Fatal("Destroy on a copied state did not clear the shared secret wrapper")
	}
}

func TestRegistrationStoreCreatesReplacesAndLoadsPrivateState(t *testing.T) {
	root := filepath.Join(t.TempDir(), "registration")
	store, err := NewRegistrationStore(root)
	if err != nil {
		t.Fatal(err)
	}
	assertRegistrationMode(t, root, 0o700)

	firstCredential := registrationTestCredential(string([]byte{0x00, 0xfb, 0xff, 's', 'e', 'c', 'r', 'e', 't'}))
	first, err := NewRegistrationState("registration-01", "cluster-profile-01", testClusterProfileRevision, firstCredential, slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer first.Destroy()
	if err := store.Store(&first); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, registrationStateFileName)
	assertRegistrationMode(t, statePath, 0o600)
	assertNoRegistrationTemps(t, root)
	raw := readRegistrationFile(t, statePath)
	defer zeroSecret(raw)
	if bytes.Contains(raw, firstCredential) {
		t.Fatal("state file contains the raw refresh credential")
	}
	encodedCredential := []byte(base64.RawURLEncoding.EncodeToString(firstCredential))
	defer zeroSecret(encodedCredential)
	if !bytes.Contains(raw, encodedCredential) || bytes.Contains(encodedCredential, []byte("=")) {
		t.Fatalf("state file does not contain canonical unpadded base64url: %s", raw)
	}
	if bytes.Contains(raw, []byte("enrollment")) || bytes.Contains(raw, []byte("session")) {
		t.Fatal("state file contains a forbidden credential class")
	}
	if !bytes.Contains(raw, []byte(`"version":"v3"`)) || !bytes.Contains(raw, []byte(`"clusterProfileRevision":"`+testClusterProfileRevision+`"`)) || !bytes.Contains(raw, []byte(`"slotPolicy":`)) {
		t.Fatal("state file does not bind registration state v3 to the cluster profile revision and slot policy")
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Destroy()
	if loaded.RegistrationUID != first.RegistrationUID || loaded.ClusterProfileID != first.ClusterProfileID || loaded.ClusterProfileRevision != first.ClusterProfileRevision || loaded.Revoked() {
		t.Fatalf("Load() = %v", loaded)
	}
	loadedCredential, ok := loaded.RefreshCredential()
	if !ok || !bytes.Equal(loadedCredential, firstCredential) {
		t.Fatal("loaded refresh credential does not match")
	}
	zeroSecret(loadedCredential)
	loadedPolicy, ok := loaded.SlotPolicy()
	if !ok || !loadedPolicy.Equal(slotPolicyForTest("codex-native", 1)) {
		t.Fatalf("loaded slot policy = %#v, %v", loadedPolicy, ok)
	}
	loadedPolicy.Profiles[0].ID = "mutated"
	loadedPolicyAgain, ok := loaded.SlotPolicy()
	if !ok || !loadedPolicyAgain.Equal(slotPolicyForTest("codex-native", 1)) {
		t.Fatal("SlotPolicy returned shared mutable storage")
	}

	secondCredential := registrationTestCredential("second-refresh-credential")
	second, err := NewRegistrationState("registration-02", "cluster-profile-02", testClusterProfileRevision, secondCredential, slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer second.Destroy()
	if err := store.Store(&second); err != nil {
		t.Fatal(err)
	}
	assertNoRegistrationTemps(t, root)
	replaced, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	defer replaced.Destroy()
	replacedCredential, ok := replaced.RefreshCredential()
	if !ok || replaced.RegistrationUID != "registration-02" || replaced.ClusterProfileID != "cluster-profile-02" || replaced.ClusterProfileRevision != testClusterProfileRevision || !bytes.Equal(replacedCredential, secondCredential) {
		t.Fatalf("replacement Load() = %v", replaced)
	}
	zeroSecret(replacedCredential)
}

func TestRegistrationStoreRevokeAndDeleteRemovePersistedCredential(t *testing.T) {
	root := filepath.Join(t.TempDir(), "registration")
	store, err := NewRegistrationStore(root)
	if err != nil {
		t.Fatal(err)
	}
	credential := registrationTestCredential("credential-to-revoke")
	state, err := NewRegistrationState("registration-01", "cluster-profile-01", testClusterProfileRevision, credential, slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Destroy()
	if err := store.Store(&state); err != nil {
		t.Fatal(err)
	}
	if err := store.Revoke(); err != nil {
		t.Fatal(err)
	}
	if err := store.Revoke(); err != nil {
		t.Fatalf("idempotent Revoke() error = %v", err)
	}

	revoked, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !revoked.Revoked() || revoked.RegistrationUID != state.RegistrationUID || revoked.ClusterProfileID != state.ClusterProfileID || revoked.ClusterProfileRevision != state.ClusterProfileRevision {
		t.Fatalf("revoked state = %v", revoked)
	}
	if secret, ok := revoked.RefreshCredential(); ok || secret != nil {
		t.Fatal("revoked state retained a refresh credential")
	}
	if policy, ok := revoked.SlotPolicy(); !ok || !policy.Equal(slotPolicyForTest("codex-native", 1)) {
		t.Fatalf("revoked state did not retain its non-secret slot policy: %#v, %v", policy, ok)
	}
	raw := readRegistrationFile(t, filepath.Join(root, registrationStateFileName))
	defer zeroSecret(raw)
	encoded := []byte(base64.RawURLEncoding.EncodeToString(credential))
	defer zeroSecret(encoded)
	if bytes.Contains(raw, credential) || bytes.Contains(raw, encoded) || !bytes.Contains(raw, []byte(`"refreshCredential":null`)) {
		t.Fatalf("revocation tombstone retained credential material: %s", raw)
	}

	staleTemp := filepath.Join(root, registrationTempPrefix+"interrupted"+registrationTempSuffix)
	if err := os.WriteFile(staleTemp, credential, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(staleTemp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale temporary file was not deleted: %v", err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrRegistrationNotFound) {
		t.Fatalf("Load() after Delete error = %v", err)
	}
	if err := store.Delete(); err != nil {
		t.Fatalf("idempotent Delete() error = %v", err)
	}
}

func TestRegistrationStoreFailsClosedForTornPrimaryAndNeverRecoversTemp(t *testing.T) {
	root := filepath.Join(t.TempDir(), "registration")
	store, err := NewRegistrationStore(root)
	if err != nil {
		t.Fatal(err)
	}
	state, err := NewRegistrationState("registration-01", "cluster-profile-01", testClusterProfileRevision, registrationTestCredential("refresh-credential"), slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Destroy()
	valid, err := encodeRegistrationState(&state)
	if err != nil {
		t.Fatal(err)
	}
	defer zeroSecret(valid)
	temporaryPath := filepath.Join(root, registrationTempPrefix+"complete"+registrationTempSuffix)
	if err := os.WriteFile(temporaryPath, valid, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrRegistrationNotFound) {
		t.Fatalf("Load() recovered an unpublished temp, error = %v", err)
	}
	store, err = NewRegistrationStore(root)
	if err != nil {
		t.Fatalf("reopen store after interrupted write: %v", err)
	}
	if _, err := os.Lstat(temporaryPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reopen did not clean interrupted temp: %v", err)
	}
	if err := os.WriteFile(temporaryPath, valid, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, registrationStateFileName), []byte(`{"version":"v3"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); err == nil || errors.Is(err, ErrRegistrationNotFound) {
		t.Fatalf("Load() accepted or hid a torn primary: %v", err)
	}
	if err := store.Store(&state); err != nil {
		t.Fatalf("Store() could not atomically repair a torn primary: %v", err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	loaded.Destroy()
}

func TestDecodeRegistrationStateRejectsNonCanonicalOrForbiddenState(t *testing.T) {
	base := `{"version":"v3","registrationUid":"registration-01","clusterProfileId":"cluster-profile-01","clusterProfileRevision":"` + testClusterProfileRevision + `","slotPolicy":{"version":1,"digest":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","profiles":[{"id":"codex-native","maxSlots":1}]},"refreshCredential":"YWJj"}`
	tests := []struct {
		name string
		raw  []byte
		want string
	}{
		{name: "torn", raw: []byte(`{"version":"v3"`), want: "one JSON object"},
		{name: "trailing document", raw: []byte(base + `{}`), want: "exactly one JSON object"},
		{name: "duplicate credential", raw: []byte(strings.Replace(base, `"refreshCredential":"YWJj"`, `"refreshCredential":"YWJj","refreshCredential":"YWJj"`, 1)), want: "duplicate JSON object key"},
		{name: "enrollment token", raw: []byte(strings.Replace(base, `"refreshCredential":`, `"enrollmentToken":"secret","refreshCredential":`, 1)), want: "exactly the documented fields"},
		{name: "session token", raw: []byte(strings.Replace(base, `"refreshCredential":`, `"sessionToken":"secret","refreshCredential":`, 1)), want: "exactly the documented fields"},
		{name: "padded base64", raw: []byte(strings.Replace(base, `"YWJj"`, `"YWJj="`, 1)), want: "canonical unpadded base64url"},
		{name: "standard base64", raw: []byte(strings.Replace(base, `"YWJj"`, `"YW+j"`, 1)), want: "canonical unpadded base64url"},
		{name: "escaped base64", raw: []byte(strings.Replace(base, `"YWJj"`, `"YW\\u004Aj"`, 1)), want: "canonical unpadded base64url"},
		{name: "empty credential", raw: []byte(strings.Replace(base, `"YWJj"`, `""`, 1)), want: "canonical unpadded base64url"},
		{name: "credential object", raw: []byte(strings.Replace(base, `"YWJj"`, `{"token":"secret"}`, 1)), want: "canonical unpadded base64url"},
		{name: "legacy v1 shape", raw: []byte(`{"version":"v1","registrationUid":"registration-01","clusterProfileId":"cluster-profile-01","refreshCredential":"YWJj"}`), want: "earlier versions are not reinterpreted"},
		{name: "old v2", raw: []byte(strings.Replace(base, `"v3"`, `"v2"`, 1)), want: "earlier versions are not reinterpreted"},
		{name: "unknown version", raw: []byte(strings.Replace(base, `"v3"`, `"v4"`, 1)), want: "version must be"},
		{name: "missing profile revision", raw: []byte(strings.Replace(base, `,"clusterProfileRevision":"`+testClusterProfileRevision+`"`, ``, 1)), want: "documented fields"},
		{name: "missing slot policy", raw: []byte(strings.Replace(base, `,"slotPolicy":{"version":1,"digest":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","profiles":[{"id":"codex-native","maxSlots":1}]}`, ``, 1)), want: "documented fields"},
		{name: "noncanonical slot policy", raw: []byte(strings.Replace(base, `{"version":1,"digest":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","profiles":[{"id":"codex-native","maxSlots":1}]}`, `{"digest":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","version":1,"profiles":[{"id":"codex-native","maxSlots":1}]}`, 1)), want: "canonical JSON"},
		{name: "unknown slot policy field", raw: []byte(strings.Replace(base, `"profiles":`, `"extra":true,"profiles":`, 1)), want: "canonical shape"},
		{name: "duplicate nested profile key", raw: []byte(strings.Replace(base, `"id":"codex-native","maxSlots":1`, `"id":"codex-native","id":"codex-native","maxSlots":1`, 1)), want: "canonical JSON"},
		{name: "invalid profile revision", raw: []byte(strings.Replace(base, testClusterProfileRevision, "sha256:ABC", 1)), want: "profile revision"},
		{name: "empty registration UID", raw: []byte(strings.Replace(base, `"registration-01"`, `""`, 1)), want: "registration UID"},
		{name: "control in profile ID", raw: []byte(strings.Replace(base, `"cluster-profile-01"`, `"cluster\\nprofile"`, 1)), want: "cluster ID must be"},
		{name: "invalid inner credential", raw: []byte(strings.Replace(base, `"YWJj"`, `"YWJjPQ"`, 1)), want: "canonical unpadded base64url bytes"},
		{name: "invalid UTF-8", raw: append([]byte(base[:len(base)-1]), 0xff, '}'), want: "not valid UTF-8"},
		{name: "oversized credential", raw: []byte(strings.Replace(base, `"YWJj"`, `"`+strings.Repeat("A", base64.RawURLEncoding.EncodedLen(maxRefreshCredentialBytes)+1)+`"`, 1)), want: "exceeds"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state, err := decodeRegistrationState(test.raw)
			state.Destroy()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("decodeRegistrationState() error = %v, want containing %q", err, test.want)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "YWJj") {
				t.Fatalf("decode error included credential-bearing input: %v", err)
			}
		})
	}

	revoked, err := decodeRegistrationState([]byte(strings.Replace(base, `"YWJj"`, `null`, 1)))
	if err != nil {
		t.Fatalf("decode revoked tombstone: %v", err)
	}
	if !revoked.Revoked() {
		t.Fatal("null refreshCredential was not decoded as a tombstone")
	}
}

func TestRegistrationStoreRejectsSymlinkTargets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic-link setup requires privileges on Windows")
	}
	parent := t.TempDir()
	realRoot := filepath.Join(parent, "real")
	if err := os.Mkdir(realRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	rootLink := filepath.Join(parent, "root-link")
	if err := os.Symlink(realRoot, rootLink); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRegistrationStore(rootLink); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("NewRegistrationStore(root symlink) error = %v", err)
	}

	store, err := NewRegistrationStore(filepath.Join(parent, "store"))
	if err != nil {
		t.Fatal(err)
	}
	state, err := NewRegistrationState("registration-01", "cluster-profile-01", testClusterProfileRevision, registrationTestCredential("refresh-credential"), slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Destroy()
	valid, err := encodeRegistrationState(&state)
	if err != nil {
		t.Fatal(err)
	}
	defer zeroSecret(valid)
	victim := filepath.Join(parent, "victim.json")
	if err := os.WriteFile(victim, valid, 0o600); err != nil {
		t.Fatal(err)
	}
	stateLink := filepath.Join(store.root, registrationStateFileName)
	if err := os.Symlink(victim, stateLink); err != nil {
		t.Fatal(err)
	}
	operations := []struct {
		name string
		run  func() error
	}{
		{name: "load", run: func() error { _, err := store.Load(); return err }},
		{name: "store", run: func() error { return store.Store(&state) }},
		{name: "revoke", run: store.Revoke},
		{name: "delete", run: store.Delete},
	}
	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			if err := operation.run(); err == nil || !strings.Contains(err.Error(), "without symbolic links") {
				t.Fatalf("operation error = %v", err)
			}
		})
	}
	if after := readRegistrationFile(t, victim); !bytes.Equal(after, valid) {
		zeroSecret(after)
		t.Fatal("state symlink operation changed its target")
	} else {
		zeroSecret(after)
	}

	if err := os.Remove(stateLink); err != nil {
		t.Fatal(err)
	}
	tempLink := filepath.Join(store.root, registrationTempPrefix+"link"+registrationTempSuffix)
	if err := os.Symlink(victim, tempLink); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(); err == nil || !strings.Contains(err.Error(), "without symbolic links") {
		t.Fatalf("Delete(temp symlink) error = %v", err)
	}
}

func TestRegistrationStoreRejectsInsecurePermissions(t *testing.T) {
	parent := t.TempDir()
	insecureRoot := filepath.Join(parent, "insecure")
	if err := os.Mkdir(insecureRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(insecureRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRegistrationStore(insecureRoot); err == nil || !strings.Contains(err.Error(), "mode 0700") {
		t.Fatalf("NewRegistrationStore(0755) error = %v", err)
	}

	state, err := NewRegistrationState("registration-01", "cluster-profile-01", testClusterProfileRevision, registrationTestCredential("refresh-credential"), slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Destroy()
	valid, err := encodeRegistrationState(&state)
	if err != nil {
		t.Fatal(err)
	}
	defer zeroSecret(valid)
	for _, operation := range []string{"load", "store", "revoke", "delete"} {
		t.Run(operation, func(t *testing.T) {
			root := filepath.Join(parent, operation)
			store, err := NewRegistrationStore(root)
			if err != nil {
				t.Fatal(err)
			}
			statePath := filepath.Join(root, registrationStateFileName)
			if err := os.WriteFile(statePath, valid, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(statePath, 0o644); err != nil {
				t.Fatal(err)
			}
			var operationErr error
			switch operation {
			case "load":
				_, operationErr = store.Load()
			case "store":
				operationErr = store.Store(&state)
			case "revoke":
				operationErr = store.Revoke()
			case "delete":
				operationErr = store.Delete()
			}
			if operationErr == nil || !strings.Contains(operationErr.Error(), "mode 0600") {
				t.Fatalf("%s error = %v", operation, operationErr)
			}
		})
	}

	root := filepath.Join(parent, "root-mode-change")
	store, err := NewRegistrationStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); err == nil || !strings.Contains(err.Error(), "mode 0700") {
		t.Fatalf("Load() after root mode change error = %v", err)
	}
}

func TestNewRegistrationStoreRejectsInvalidRootPaths(t *testing.T) {
	if _, err := NewRegistrationStore("relative/path"); err == nil || !strings.Contains(err.Error(), "absolute normalized") {
		t.Fatalf("relative root error = %v", err)
	}
	if _, err := NewRegistrationStore(string(filepath.Separator)); err == nil || !strings.Contains(err.Error(), "not a permitted") {
		t.Fatalf("filesystem root error = %v", err)
	}
	regularPath := filepath.Join(t.TempDir(), "regular")
	if err := os.WriteFile(regularPath, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRegistrationStore(regularPath); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("regular file root error = %v", err)
	}
}

func TestNewRegistrationStateEnforcesPublishedIdentityAndCredentialBounds(t *testing.T) {
	validCredential := registrationTestCredential("valid-refresh-token")
	tests := []struct {
		name              string
		registrationUID   string
		clusterProfileID  string
		refreshCredential []byte
		want              string
	}{
		{name: "registration space", registrationUID: "registration 1", clusterProfileID: "cluster-01", refreshCredential: validCredential, want: "registration UID"},
		{name: "registration unicode", registrationUID: "registration-а", clusterProfileID: "cluster-01", refreshCredential: validCredential, want: "registration UID"},
		{name: "registration leading punctuation", registrationUID: "-registration", clusterProfileID: "cluster-01", refreshCredential: validCredential, want: "registration UID"},
		{name: "registration too long", registrationUID: strings.Repeat("a", maxRegistrationIDBytes+1), clusterProfileID: "cluster-01", refreshCredential: validCredential, want: "registration UID"},
		{name: "cluster uppercase", registrationUID: "registration-01", clusterProfileID: "Cluster-01", refreshCredential: validCredential, want: "cluster ID must be"},
		{name: "cluster too long", registrationUID: "registration-01", clusterProfileID: strings.Repeat("a", 64), refreshCredential: validCredential, want: "cluster ID must be"},
		{name: "credential arbitrary binary", registrationUID: "registration-01", clusterProfileID: "cluster-01", refreshCredential: []byte{0x00, 0xff}, want: "canonical unpadded base64url"},
		{name: "credential space", registrationUID: "registration-01", clusterProfileID: "cluster-01", refreshCredential: []byte("abc def"), want: "canonical unpadded base64url"},
		{name: "credential unicode", registrationUID: "registration-01", clusterProfileID: "cluster-01", refreshCredential: []byte("токен"), want: "canonical unpadded base64url"},
		{name: "credential padding", registrationUID: "registration-01", clusterProfileID: "cluster-01", refreshCredential: []byte("YWJj="), want: "canonical unpadded base64url"},
		{name: "credential noncanonical tail", registrationUID: "registration-01", clusterProfileID: "cluster-01", refreshCredential: []byte("ab"), want: "canonical unpadded base64url"},
		{name: "credential empty", registrationUID: "registration-01", clusterProfileID: "cluster-01", refreshCredential: nil, want: "between 1 and"},
		{name: "credential too long", registrationUID: "registration-01", clusterProfileID: "cluster-01", refreshCredential: []byte(strings.Repeat("A", maxRefreshCredentialBytes+1)), want: "between 1 and"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state, err := NewRegistrationState(test.registrationUID, test.clusterProfileID, testClusterProfileRevision, test.refreshCredential, slotPolicyForTest("codex-native", 1))
			state.Destroy()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("NewRegistrationState() error = %v, want containing %q", err, test.want)
			}
		})
	}

	for _, registrationUID := range []string{"a", "A0", "registration.one_two~three-four"} {
		state, err := NewRegistrationState(registrationUID, "cluster-01", testClusterProfileRevision, validCredential, slotPolicyForTest("codex-native", 1))
		if err != nil {
			t.Fatalf("NewRegistrationState(%q) error = %v", registrationUID, err)
		}
		state.Destroy()
	}
	for _, revision := range []string{"", "sha256:ABC", "sha256:" + strings.Repeat("A", 64), "sha512:" + strings.Repeat("a", 64)} {
		state, err := NewRegistrationState("registration-01", "cluster-01", revision, validCredential, slotPolicyForTest("codex-native", 1))
		state.Destroy()
		if err == nil || !strings.Contains(err.Error(), "profile revision") {
			t.Fatalf("NewRegistrationState(revision=%q) error = %v", revision, err)
		}
	}
}

func assertRegistrationMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != want {
		t.Fatalf("%s mode = %v, want %04o without symlink", path, info.Mode(), want)
	}
}

func assertNoRegistrationTemps(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), registrationTempPrefix) {
			t.Fatalf("temporary registration file remained after publish: %s", entry.Name())
		}
	}
}

func readRegistrationFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func registrationTestCredential(seed string) []byte {
	return []byte(base64.RawURLEncoding.EncodeToString([]byte(seed)))
}
