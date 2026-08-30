package managed

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/transport"
)

const (
	RegistrationStateVersionV3 = "v3"

	registrationStateFileName = "managed-registration.json"
	registrationTempPrefix    = ".managed-registration-"
	registrationTempSuffix    = ".tmp"

	maxRegistrationStateBytes = 64 << 10
	maxRegistrationIDBytes    = 253
	maxRefreshCredentialBytes = 4 << 10
)

var registrationUIDPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._~-]{0,251}[A-Za-z0-9])?$`)

// ErrRegistrationNotFound reports that the managed node has no durable
// registration state. Stale atomic-write files are never treated as state.
var ErrRegistrationNotFound = errors.New("managed registration state not found")

// ErrRegistrationExists reports that a create-only registration publish found
// an existing active state or revocation tombstone. Callers must make an
// explicit recovery or deletion decision rather than replacing it implicitly.
var ErrRegistrationExists = errors.New("managed registration state already exists")

// RegistrationState is the local durable identity of one managed node.
//
// Refresh credentials are deliberately kept in an unexported byte slice. Use
// RefreshCredential to obtain an owned copy and Destroy as soon as the state is
// no longer needed. Formatting a RegistrationState always redacts the secret.
// A revoked state retains only the non-secret cluster binding and immutable
// slot-policy projection. This preserves an auditable authority boundary while
// removing every credential that could authenticate a future session.
type RegistrationState struct {
	RegistrationUID        string
	ClusterProfileID       string
	ClusterProfileRevision string

	refreshCredential *opaqueRefreshCredential
	slotPolicy        *SlotCapabilityPolicy
}

type opaqueRefreshCredential struct {
	bytes []byte
}

// NewRegistrationState validates and copies one active registration. The
// credential must already be the canonical unpadded-base64url bytes returned
// by the provider protocol. The caller retains ownership of
// refreshCredential and should clear its own copy when it is no longer needed.
func NewRegistrationState(registrationUID, clusterProfileID, clusterProfileRevision string, refreshCredential []byte, slotPolicy SlotCapabilityPolicy) (RegistrationState, error) {
	policyCopy := slotPolicy.Clone()
	state := RegistrationState{
		RegistrationUID:        registrationUID,
		ClusterProfileID:       clusterProfileID,
		ClusterProfileRevision: clusterProfileRevision,
		refreshCredential:      &opaqueRefreshCredential{bytes: cloneSecret(refreshCredential)},
		slotPolicy:             &policyCopy,
	}
	if err := validateRegistrationState(&state, false); err != nil {
		state.Destroy()
		return RegistrationState{}, err
	}
	return state, nil
}

// SlotPolicy returns an independent copy of the immutable server-issued
// policy projection persisted with this registration.
func (state *RegistrationState) SlotPolicy() (SlotCapabilityPolicy, bool) {
	if state == nil || state.slotPolicy == nil {
		return SlotCapabilityPolicy{}, false
	}
	return state.slotPolicy.Clone(), true
}

// RefreshCredential returns an owned copy of the opaque refresh credential.
// The boolean is false after revocation. Callers should clear the returned
// bytes after use.
func (state *RegistrationState) RefreshCredential() ([]byte, bool) {
	if state == nil || state.refreshCredential == nil || len(state.refreshCredential.bytes) == 0 {
		return nil, false
	}
	return cloneSecret(state.refreshCredential.bytes), true
}

// Revoked reports whether the durable state is a non-secret revocation
// tombstone.
func (state *RegistrationState) Revoked() bool {
	return state != nil && (state.refreshCredential == nil || len(state.refreshCredential.bytes) == 0)
}

// Destroy clears the in-memory refresh credential on a best-effort basis.
// Go and the operating system do not guarantee that every historical copy has
// been removed from memory.
func (state *RegistrationState) Destroy() {
	if state == nil {
		return
	}
	if state.refreshCredential != nil {
		zeroSecret(state.refreshCredential.bytes)
		state.refreshCredential.bytes = nil
	}
	state.refreshCredential = nil
}

// Format prevents fmt from reflecting the unexported credential bytes for any
// formatting verb.
func (state RegistrationState) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed registration state [refresh credential redacted]")
}

// MarshalJSON prevents a credential-bearing in-memory value from entering an
// unrelated JSON document. RegistrationStore uses its own narrow encoder.
func (state RegistrationState) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("managed registration state cannot be JSON encoded outside RegistrationStore")
}

// UnmarshalJSON keeps the corresponding decoding boundary private to
// RegistrationStore as well.
func (state *RegistrationState) UnmarshalJSON(_ []byte) error {
	return fmt.Errorf("managed registration state cannot be JSON decoded outside RegistrationStore")
}

// RegistrationStore persists one managed registration below an owner-private
// root. It defines only local storage semantics; it is not an enrollment or
// session protocol. A single process must own a registration root at a time.
type RegistrationStore struct {
	mu           sync.Mutex
	root         string
	expectedRoot os.FileInfo
}

// NewRegistrationStore creates or validates an owner-private 0700 root and
// removes valid owner-private temp files left by this store after a previous
// interruption. The root itself and the state file must not be symbolic links.
// Parent symbolic links are resolved once, and the resolved root is retained.
func NewRegistrationStore(rootPath string) (*RegistrationStore, error) {
	return newRegistrationStore(rootPath, nil)
}

func newRegistrationStore(rootPath string, expectedRoot os.FileInfo) (*RegistrationStore, error) {
	if strings.TrimSpace(rootPath) == "" || !filepath.IsAbs(rootPath) || filepath.Clean(rootPath) != rootPath {
		return nil, fmt.Errorf("managed registration root must be an absolute normalized path")
	}
	if strings.ContainsRune(rootPath, '\x00') || filepath.Clean(rootPath) == string(filepath.Separator) {
		return nil, fmt.Errorf("managed registration root is not a permitted private directory")
	}
	if err := os.Mkdir(rootPath, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create managed registration root: %w", err)
	}
	linkInfo, err := os.Lstat(rootPath)
	if err != nil {
		return nil, fmt.Errorf("inspect managed registration root: %w", err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("managed registration root must not be a symbolic link")
	}
	resolved, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return nil, fmt.Errorf("resolve managed registration root: %w", err)
	}
	resolved = filepath.Clean(resolved)
	if err := validateRegistrationRoot(resolved); err != nil {
		return nil, err
	}
	store := &RegistrationStore{root: resolved, expectedRoot: expectedRoot}
	root, rootInfo, err := store.openRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	cleaned, err := cleanupRegistrationTemps(root, store.root)
	if err != nil {
		return nil, err
	}
	if cleaned {
		if err := syncRegistrationRoot(store.root, rootInfo); err != nil {
			return nil, err
		}
	}
	return store, nil
}

// Load reads either an active registration or a revoked tombstone. A partial
// primary file fails closed; atomic-write temporary files are never recovered
// implicitly.
func (store *RegistrationStore) Load() (RegistrationState, error) {
	store.mu.Lock()
	defer store.mu.Unlock()

	root, _, err := store.openRoot()
	if err != nil {
		return RegistrationState{}, err
	}
	defer root.Close()
	return loadRegistrationState(root)
}

// Create atomically publishes a new active registration and fails closed when
// an active state or revocation tombstone already exists. Under the documented
// single-process ownership contract, it never replaces an existing primary
// state. It persists neither enrollment credentials nor short-lived session
// tokens.
func (store *RegistrationStore) Create(state *RegistrationState) error {
	store.mu.Lock()
	defer store.mu.Unlock()

	if err := validateRegistrationState(state, false); err != nil {
		return err
	}
	root, rootInfo, err := store.openRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	if err := requireRegistrationAbsent(root); err != nil {
		return err
	}
	return store.persist(root, rootInfo, state, false, true)
}

// Store atomically creates or replaces the active registration state. It
// persists neither enrollment credentials nor short-lived session tokens.
func (store *RegistrationStore) Store(state *RegistrationState) error {
	store.mu.Lock()
	defer store.mu.Unlock()

	if err := validateRegistrationState(state, false); err != nil {
		return err
	}
	root, rootInfo, err := store.openRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	return store.persist(root, rootInfo, state, false, false)
}

// Revoke atomically replaces an active registration with a tombstone that
// keeps only its non-secret identifiers. Revocation is idempotent.
func (store *RegistrationStore) Revoke() error {
	store.mu.Lock()
	defer store.mu.Unlock()

	root, rootInfo, err := store.openRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	state, err := loadRegistrationState(root)
	if err != nil {
		return err
	}
	defer state.Destroy()
	if state.Revoked() {
		return nil
	}
	state.Destroy()
	return store.persist(root, rootInfo, &state, true, false)
}

// Delete removes the primary state and any owner-private temporary files left
// by an interrupted atomic write. It is idempotent when no state exists.
func (store *RegistrationStore) Delete() error {
	store.mu.Lock()
	defer store.mu.Unlock()

	root, rootInfo, err := store.openRoot()
	if err != nil {
		return err
	}
	defer root.Close()

	changed := false
	if info, inspectErr := root.Lstat(registrationStateFileName); inspectErr == nil {
		if err := validateRegistrationFileInfo(info, "managed registration state"); err != nil {
			return err
		}
		if err := root.Remove(registrationStateFileName); err != nil {
			return fmt.Errorf("delete managed registration state: %w", err)
		}
		changed = true
	} else if !errors.Is(inspectErr, os.ErrNotExist) {
		return fmt.Errorf("inspect managed registration state: %w", inspectErr)
	}

	cleaned, err := cleanupRegistrationTemps(root, store.root)
	if err != nil {
		return err
	}
	if cleaned {
		changed = true
	}
	if changed {
		return syncRegistrationRoot(store.root, rootInfo)
	}
	return nil
}

func (store *RegistrationStore) persist(root *os.Root, rootInfo os.FileInfo, state *RegistrationState, allowRevoked, createOnly bool) error {
	if err := validateRegistrationState(state, allowRevoked); err != nil {
		return err
	}
	if createOnly {
		if err := requireRegistrationAbsent(root); err != nil {
			return err
		}
	} else {
		if err := inspectRegistrationTarget(root); err != nil {
			return err
		}
	}

	payload, err := encodeRegistrationState(state)
	if err != nil {
		return err
	}
	defer zeroSecret(payload)

	temporaryName, temporaryFile, err := createRegistrationTemp(root)
	if err != nil {
		return err
	}
	temporaryPublished := false
	defer func() {
		_ = temporaryFile.Close()
		if !temporaryPublished {
			_ = root.Remove(temporaryName)
		}
	}()
	if err := temporaryFile.Chmod(0o600); err != nil {
		return fmt.Errorf("protect managed registration temporary file: %w", err)
	}
	written, err := temporaryFile.Write(payload)
	if err != nil {
		return fmt.Errorf("write managed registration temporary file: %w", err)
	}
	if written != len(payload) {
		return fmt.Errorf("write managed registration temporary file: %w", io.ErrShortWrite)
	}
	if err := temporaryFile.Sync(); err != nil {
		return fmt.Errorf("sync managed registration temporary file: %w", err)
	}
	writtenInfo, err := temporaryFile.Stat()
	if err != nil {
		return fmt.Errorf("inspect opened managed registration temporary file: %w", err)
	}
	if err := temporaryFile.Close(); err != nil {
		return fmt.Errorf("close managed registration temporary file: %w", err)
	}
	temporaryInfo, err := root.Lstat(temporaryName)
	if err != nil {
		return fmt.Errorf("inspect managed registration temporary file: %w", err)
	}
	if err := validateRegistrationFileInfo(temporaryInfo, "managed registration temporary file"); err != nil {
		return err
	}
	if !os.SameFile(writtenInfo, temporaryInfo) || writtenInfo.Size() != temporaryInfo.Size() || writtenInfo.Mode() != temporaryInfo.Mode() {
		return fmt.Errorf("managed registration temporary file changed before publish")
	}
	if createOnly {
		if err := requireRegistrationAbsent(root); err != nil {
			return err
		}
	} else {
		if err := inspectRegistrationTarget(root); err != nil {
			return err
		}
	}
	if err := root.Rename(temporaryName, registrationStateFileName); err != nil {
		return fmt.Errorf("publish managed registration state: %w", err)
	}
	temporaryPublished = true
	if info, err := root.Lstat(registrationStateFileName); err != nil {
		return fmt.Errorf("inspect published managed registration state: %w", err)
	} else if err := validateRegistrationFileInfo(info, "managed registration state"); err != nil {
		return err
	} else if !os.SameFile(temporaryInfo, info) || temporaryInfo.Size() != info.Size() || temporaryInfo.Mode() != info.Mode() {
		return fmt.Errorf("managed registration state changed while it was published")
	}
	return syncRegistrationRoot(store.root, rootInfo)
}

func requireRegistrationAbsent(root *os.Root) error {
	info, err := root.Lstat(registrationStateFileName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect managed registration state: %w", err)
	}
	if err := validateRegistrationFileInfo(info, "managed registration state"); err != nil {
		return err
	}
	return ErrRegistrationExists
}

func inspectRegistrationTarget(root *os.Root) error {
	info, err := root.Lstat(registrationStateFileName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect managed registration state: %w", err)
	}
	return validateRegistrationFileInfo(info, "managed registration state")
}

func (store *RegistrationStore) openRoot() (*os.Root, os.FileInfo, error) {
	if store == nil || store.root == "" {
		return nil, nil, fmt.Errorf("managed registration store is not initialized")
	}
	if err := validateRegistrationRoot(store.root); err != nil {
		return nil, nil, err
	}
	rootInfo, err := os.Lstat(store.root)
	if err != nil {
		return nil, nil, fmt.Errorf("inspect managed registration root: %w", err)
	}
	if store.expectedRoot != nil && !os.SameFile(store.expectedRoot, rootInfo) {
		return nil, nil, fmt.Errorf("managed registration root no longer matches the process lease")
	}
	root, err := os.OpenRoot(store.root)
	if err != nil {
		return nil, nil, fmt.Errorf("open managed registration root: %w", err)
	}
	openedInfo, err := root.Stat(".")
	if err != nil || !os.SameFile(rootInfo, openedInfo) || store.expectedRoot != nil && !os.SameFile(store.expectedRoot, openedInfo) {
		_ = root.Close()
		return nil, nil, fmt.Errorf("managed registration root changed while it was opened")
	}
	return root, rootInfo, nil
}

func loadRegistrationState(root *os.Root) (RegistrationState, error) {
	identity, err := root.Lstat(registrationStateFileName)
	if errors.Is(err, os.ErrNotExist) {
		return RegistrationState{}, ErrRegistrationNotFound
	}
	if err != nil {
		return RegistrationState{}, fmt.Errorf("inspect managed registration state: %w", err)
	}
	if err := validateRegistrationFileInfo(identity, "managed registration state"); err != nil {
		return RegistrationState{}, err
	}
	if identity.Size() > maxRegistrationStateBytes {
		return RegistrationState{}, fmt.Errorf("managed registration state exceeds %d bytes", maxRegistrationStateBytes)
	}
	file, err := root.OpenFile(registrationStateFileName, os.O_RDONLY, 0)
	if err != nil {
		return RegistrationState{}, fmt.Errorf("open managed registration state: %w", err)
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil || !os.SameFile(identity, openedInfo) || identity.Mode() != openedInfo.Mode() || identity.Size() != openedInfo.Size() {
		return RegistrationState{}, fmt.Errorf("managed registration state changed while it was opened")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxRegistrationStateBytes+1))
	if err != nil {
		return RegistrationState{}, fmt.Errorf("read managed registration state: %w", err)
	}
	defer zeroSecret(raw)
	if len(raw) > maxRegistrationStateBytes {
		return RegistrationState{}, fmt.Errorf("managed registration state exceeds %d bytes", maxRegistrationStateBytes)
	}
	afterRead, err := file.Stat()
	if err != nil || !os.SameFile(identity, afterRead) || identity.Mode() != afterRead.Mode() || identity.Size() != afterRead.Size() || !identity.ModTime().Equal(afterRead.ModTime()) {
		return RegistrationState{}, fmt.Errorf("managed registration state changed while it was read")
	}
	pathAfterRead, err := root.Lstat(registrationStateFileName)
	if err != nil || pathAfterRead.Mode()&os.ModeSymlink != 0 || !os.SameFile(identity, pathAfterRead) || identity.Mode() != pathAfterRead.Mode() || identity.Size() != pathAfterRead.Size() || !identity.ModTime().Equal(pathAfterRead.ModTime()) {
		return RegistrationState{}, fmt.Errorf("managed registration state path changed while it was read")
	}
	return decodeRegistrationState(raw)
}

func encodeRegistrationState(state *RegistrationState) ([]byte, error) {
	if err := validateRegistrationState(state, true); err != nil {
		return nil, err
	}
	registrationUID, err := json.Marshal(state.RegistrationUID)
	if err != nil {
		return nil, fmt.Errorf("encode managed registration UID: %w", err)
	}
	clusterProfileID, err := json.Marshal(state.ClusterProfileID)
	if err != nil {
		return nil, fmt.Errorf("encode managed cluster profile ID: %w", err)
	}
	clusterProfileRevision, err := json.Marshal(state.ClusterProfileRevision)
	if err != nil {
		return nil, fmt.Errorf("encode managed cluster profile revision: %w", err)
	}
	slotPolicy, err := json.Marshal(state.slotPolicy)
	if err != nil {
		return nil, fmt.Errorf("encode managed slot capability policy: %w", err)
	}
	credential := registrationCredentialBytes(state)
	payload := make([]byte, 0, len(registrationUID)+len(clusterProfileID)+len(clusterProfileRevision)+len(slotPolicy)+base64.RawURLEncoding.EncodedLen(len(credential))+208)
	payload = append(payload, `{"version":"v3","registrationUid":`...)
	payload = append(payload, registrationUID...)
	payload = append(payload, `,"clusterProfileId":`...)
	payload = append(payload, clusterProfileID...)
	payload = append(payload, `,"clusterProfileRevision":`...)
	payload = append(payload, clusterProfileRevision...)
	payload = append(payload, `,"slotPolicy":`...)
	payload = append(payload, slotPolicy...)
	payload = append(payload, `,"refreshCredential":`...)
	if len(credential) == 0 {
		payload = append(payload, "null}\n"...)
		return payload, nil
	}
	encoded := make([]byte, base64.RawURLEncoding.EncodedLen(len(credential)))
	base64.RawURLEncoding.Encode(encoded, credential)
	defer zeroSecret(encoded)
	payload = append(payload, '"')
	payload = append(payload, encoded...)
	payload = append(payload, '"', '}', '\n')
	return payload, nil
}

func decodeRegistrationState(raw []byte) (RegistrationState, error) {
	if len(raw) > maxRegistrationStateBytes {
		return RegistrationState{}, fmt.Errorf("managed registration state exceeds %d bytes", maxRegistrationStateBytes)
	}
	if !utf8.Valid(raw) {
		return RegistrationState{}, fmt.Errorf("managed registration state is not valid UTF-8")
	}
	if err := rejectInvalidUnicodeEscapes(raw); err != nil {
		return RegistrationState{}, fmt.Errorf("managed registration state contains invalid Unicode: %w", err)
	}
	fields, err := decodeRegistrationFields(raw)
	if err != nil {
		return RegistrationState{}, err
	}
	defer func() {
		for _, field := range fields {
			zeroSecret(field)
		}
	}()
	var version string
	if err := json.Unmarshal(fields["version"], &version); err != nil || version != RegistrationStateVersionV3 {
		return RegistrationState{}, fmt.Errorf("managed registration state version must be %q; earlier versions are not reinterpreted", RegistrationStateVersionV3)
	}
	if err := requireExactKeys(fields, "version", "registrationUid", "clusterProfileId", "clusterProfileRevision", "slotPolicy", "refreshCredential"); err != nil {
		return RegistrationState{}, fmt.Errorf("managed registration state %w", err)
	}
	var registrationUID, clusterProfileID, clusterProfileRevision string
	if err := json.Unmarshal(fields["registrationUid"], &registrationUID); err != nil {
		return RegistrationState{}, fmt.Errorf("managed registration UID must be a string")
	}
	if err := json.Unmarshal(fields["clusterProfileId"], &clusterProfileID); err != nil {
		return RegistrationState{}, fmt.Errorf("managed cluster profile ID must be a string")
	}
	if err := json.Unmarshal(fields["clusterProfileRevision"], &clusterProfileRevision); err != nil {
		return RegistrationState{}, fmt.Errorf("managed cluster profile revision must be a string")
	}
	state := RegistrationState{
		RegistrationUID:        registrationUID,
		ClusterProfileID:       clusterProfileID,
		ClusterProfileRevision: clusterProfileRevision,
	}
	policy, err := decodeSlotCapabilityPolicy(fields["slotPolicy"])
	if err != nil {
		return RegistrationState{}, err
	}
	state.slotPolicy = &policy
	credentialField := bytes.TrimSpace(fields["refreshCredential"])
	if !bytes.Equal(credentialField, []byte("null")) {
		credential, err := decodeRefreshCredential(credentialField)
		if err != nil {
			return RegistrationState{}, err
		}
		state.refreshCredential = &opaqueRefreshCredential{bytes: credential}
	}
	if err := validateRegistrationState(&state, true); err != nil {
		state.Destroy()
		return RegistrationState{}, err
	}
	return state, nil
}

func decodeRegistrationFields(raw []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, fmt.Errorf("managed registration state must be one JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return nil, fmt.Errorf("managed registration state must be one JSON object")
	}
	fields := make(map[string]json.RawMessage, 4)
	valid := false
	defer func() {
		if valid {
			return
		}
		for _, field := range fields {
			zeroSecret(field)
		}
	}()
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("decode managed registration state: %w", err)
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, fmt.Errorf("managed registration state contains a non-string field name")
		}
		if _, duplicate := fields[key]; duplicate {
			return nil, fmt.Errorf("managed registration state contains a duplicate JSON object key")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, fmt.Errorf("managed registration state must be one JSON object")
			}
			return nil, fmt.Errorf("decode managed registration state: %w", err)
		}
		fields[key] = value
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return nil, fmt.Errorf("managed registration state must be one JSON object")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("managed registration state must contain exactly one JSON object")
	}
	valid = true
	return fields, nil
}

func decodeRefreshCredential(raw []byte) ([]byte, error) {
	if len(raw) < 3 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil, fmt.Errorf("managed refresh credential must be canonical unpadded base64url or null")
	}
	encoded := raw[1 : len(raw)-1]
	if len(encoded) > base64.RawURLEncoding.EncodedLen(maxRefreshCredentialBytes) {
		return nil, fmt.Errorf("managed refresh credential exceeds %d bytes", maxRefreshCredentialBytes)
	}
	for _, character := range encoded {
		if (character >= 'A' && character <= 'Z') || (character >= 'a' && character <= 'z') ||
			(character >= '0' && character <= '9') || character == '-' || character == '_' {
			continue
		}
		return nil, fmt.Errorf("managed refresh credential must be canonical unpadded base64url or null")
	}
	credential := make([]byte, base64.RawURLEncoding.DecodedLen(len(encoded)))
	written, err := base64.RawURLEncoding.Strict().Decode(credential, encoded)
	if err != nil || written == 0 || written > maxRefreshCredentialBytes {
		zeroSecret(credential)
		return nil, fmt.Errorf("managed refresh credential must be between 1 and %d bytes of canonical unpadded base64url", maxRefreshCredentialBytes)
	}
	credential = credential[:written]
	canonical := make([]byte, base64.RawURLEncoding.EncodedLen(len(credential)))
	base64.RawURLEncoding.Encode(canonical, credential)
	if !bytes.Equal(canonical, encoded) {
		zeroSecret(canonical)
		zeroSecret(credential)
		return nil, fmt.Errorf("managed refresh credential must be canonical unpadded base64url or null")
	}
	zeroSecret(canonical)
	return credential, nil
}

func validateRegistrationState(state *RegistrationState, allowRevoked bool) error {
	if state == nil {
		return fmt.Errorf("managed registration state is required")
	}
	if err := validateRegistrationUID(state.RegistrationUID); err != nil {
		return err
	}
	if _, err := transport.ParseClusterID(state.ClusterProfileID); err != nil {
		return fmt.Errorf("managed cluster profile ID: %w", err)
	}
	if err := validateClusterProfileRevision(state.ClusterProfileRevision); err != nil {
		return err
	}
	if state.slotPolicy == nil {
		return fmt.Errorf("managed slot capability policy is required")
	}
	if err := ValidateSlotCapabilityPolicy(*state.slotPolicy); err != nil {
		return fmt.Errorf("managed slot capability policy: %w", err)
	}
	credential := registrationCredentialBytes(state)
	if len(credential) == 0 {
		if allowRevoked {
			return nil
		}
		return fmt.Errorf("managed refresh credential must contain between 1 and %d canonical unpadded base64url bytes", maxRefreshCredentialBytes)
	}
	if err := validateRefreshCredentialBytes(credential); err != nil {
		return err
	}
	return nil
}

func decodeSlotCapabilityPolicy(raw []byte) (SlotCapabilityPolicy, error) {
	trimmed := bytes.TrimSpace(raw)
	var policy SlotCapabilityPolicy
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		return SlotCapabilityPolicy{}, fmt.Errorf("managed slot capability policy must use the documented canonical shape")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return SlotCapabilityPolicy{}, fmt.Errorf("managed slot capability policy must contain exactly one object")
	}
	if err := ValidateSlotCapabilityPolicy(policy); err != nil {
		return SlotCapabilityPolicy{}, fmt.Errorf("managed slot capability policy: %w", err)
	}
	canonical, err := json.Marshal(policy)
	if err != nil {
		return SlotCapabilityPolicy{}, fmt.Errorf("encode managed slot capability policy: %w", err)
	}
	if !bytes.Equal(canonical, trimmed) {
		return SlotCapabilityPolicy{}, fmt.Errorf("managed slot capability policy must use canonical JSON without duplicate or reordered fields")
	}
	return policy.Clone(), nil
}

func validateRefreshCredentialBytes(credential []byte) error {
	return validateCanonicalCredentialBytes("managed refresh credential", credential)
}

func validateCanonicalCredentialBytes(label string, credential []byte) error {
	if len(credential) == 0 || len(credential) > maxRefreshCredentialBytes {
		return fmt.Errorf("%s must contain between 1 and %d canonical unpadded base64url bytes", label, maxRefreshCredentialBytes)
	}
	for _, character := range credential {
		if (character >= 'A' && character <= 'Z') || (character >= 'a' && character <= 'z') ||
			(character >= '0' && character <= '9') || character == '-' || character == '_' {
			continue
		}
		return fmt.Errorf("%s must contain canonical unpadded base64url bytes", label)
	}
	decoded := make([]byte, base64.RawURLEncoding.DecodedLen(len(credential)))
	written, err := base64.RawURLEncoding.Strict().Decode(decoded, credential)
	if err != nil || written == 0 {
		zeroSecret(decoded)
		return fmt.Errorf("%s must contain canonical unpadded base64url bytes", label)
	}
	decoded = decoded[:written]
	canonical := make([]byte, base64.RawURLEncoding.EncodedLen(len(decoded)))
	base64.RawURLEncoding.Encode(canonical, decoded)
	valid := bytes.Equal(canonical, credential)
	zeroSecret(canonical)
	zeroSecret(decoded)
	if !valid {
		return fmt.Errorf("%s must contain canonical unpadded base64url bytes", label)
	}
	return nil
}

func validateRegistrationUID(registrationUID string) error {
	if len(registrationUID) == 0 || len(registrationUID) > maxRegistrationIDBytes || !registrationUIDPattern.MatchString(registrationUID) {
		return fmt.Errorf("managed registration UID must be 1-%d ASCII letters, digits, '.', '_', '~', or '-' and start and end with a letter or digit", maxRegistrationIDBytes)
	}
	return nil
}

func validateRegistrationRoot(rootPath string) error {
	info, err := os.Lstat(rootPath)
	if err != nil {
		return fmt.Errorf("inspect managed registration root: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("managed registration root must be a directory without symbolic links")
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("managed registration root must use mode 0700")
	}
	if err := validateRegistrationParents(filepath.Dir(rootPath)); err != nil {
		return err
	}
	return nil
}

func validateRegistrationParents(directory string) error {
	for current := filepath.Clean(directory); ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err != nil {
			return fmt.Errorf("inspect managed registration root parent: %w", err)
		}
		if !info.IsDir() {
			return fmt.Errorf("managed registration root parent must be a directory")
		}
		if info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("managed registration root parent must not be writable by group or other users")
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
	}
}

func validateRegistrationFileInfo(info os.FileInfo, label string) error {
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%s must be a regular file without symbolic links", label)
	}
	if info.Mode().Perm() != 0o600 {
		return fmt.Errorf("%s must use mode 0600", label)
	}
	return nil
}

func createRegistrationTemp(root *os.Root) (string, *os.File, error) {
	var randomBytes [16]byte
	if _, err := io.ReadFull(rand.Reader, randomBytes[:]); err != nil {
		return "", nil, fmt.Errorf("generate managed registration temporary name: %w", err)
	}
	name := registrationTempPrefix + hex.EncodeToString(randomBytes[:]) + registrationTempSuffix
	file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", nil, fmt.Errorf("create managed registration temporary file: %w", err)
	}
	return name, file, nil
}

func cleanupRegistrationTemps(root *os.Root, rootPath string) (bool, error) {
	entries, err := os.ReadDir(rootPath)
	if err != nil {
		return false, fmt.Errorf("list managed registration root: %w", err)
	}
	changed := false
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, registrationTempPrefix) || !strings.HasSuffix(name, registrationTempSuffix) {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil {
			return changed, fmt.Errorf("inspect managed registration temporary file: %w", err)
		}
		if err := validateRegistrationFileInfo(info, "managed registration temporary file"); err != nil {
			return changed, err
		}
		if err := root.Remove(name); err != nil {
			return changed, fmt.Errorf("delete managed registration temporary file: %w", err)
		}
		changed = true
	}
	return changed, nil
}

func syncRegistrationRoot(rootPath string, identity os.FileInfo) error {
	directory, err := os.Open(rootPath)
	if err != nil {
		return fmt.Errorf("open managed registration root for sync: %w", err)
	}
	defer directory.Close()
	openedInfo, err := directory.Stat()
	if err != nil || !os.SameFile(identity, openedInfo) {
		return fmt.Errorf("managed registration root changed before sync")
	}
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync managed registration root: %w", err)
	}
	return nil
}

func cloneSecret(secret []byte) []byte {
	if len(secret) == 0 {
		return nil
	}
	cloned := make([]byte, len(secret))
	copy(cloned, secret)
	return cloned
}

func zeroSecret(secret []byte) {
	for index := range secret {
		secret[index] = 0
	}
	runtime.KeepAlive(secret)
}

func registrationCredentialBytes(state *RegistrationState) []byte {
	if state == nil || state.refreshCredential == nil {
		return nil
	}
	return state.refreshCredential.bytes
}
