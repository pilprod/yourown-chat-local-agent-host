// Package materialize validates a trusted, node-local runtime profile and
// materializes its non-secret artifacts into one isolated runner slot.
//
// The profile is deliberately not an A2A or cluster wire contract. A future
// managed-worker adapter may translate a validated cluster runtime profile into
// this narrower local allowlist, but callers cannot use it to inject credentials
// or arbitrary MCP connection details.
package materialize

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	ProfileVersionV1   = "v1"
	maxProfileBytes    = 4 << 20
	maxInstructionSize = 64 << 10
	maxSkillFileSize   = 256 << 10
	maxSkillTotalSize  = 2 << 20
	maxSkills          = 64
	maxFilesPerSkill   = 128
	maxTotalSkillFiles = 512
	maxSkillPathBytes  = 240
	maxJSONDepth       = 64
)

var (
	profileIDPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	skillNamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	skillPathPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	digestPattern    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Provider identifies an executable and the runtime-specific skill location
// that may be populated from the trusted profile.
type Provider string

const (
	ProviderCodex  Provider = "codex"
	ProviderClaude Provider = "claude"
)

// Profile is the strict node-local runnerProfile v1 document. Every JSON field
// is required, including empty arrays. MCPServer is intentionally uninhabited
// in v1: any non-empty mcpServers array is rejected until a trusted logical MCP
// mapper/relay exists.
type Profile struct {
	Version     string       `json:"version"`
	ProfileID   string       `json:"profileId"`
	Revision    string       `json:"revision"`
	Executables []Executable `json:"executables"`
	Instruction Artifact     `json:"instruction"`
	Skills      []Skill      `json:"skills"`
	MCPServers  []MCPServer  `json:"mcpServers"`
}

// Executable pins one provider CLI by canonical regular-file digest and exact
// trimmed `--version` stdout. It carries no environment or credentials.
type Executable struct {
	Provider Provider `json:"provider"`
	Path     string   `json:"path"`
	SHA256   string   `json:"sha256"`
	Version  string   `json:"version"`
}

// Artifact is inline trusted text with an independent content digest.
type Artifact struct {
	Content string `json:"content"`
	SHA256  string `json:"sha256"`
}

// Skill is an explicitly allowlisted bundle. Files must be sorted and include
// SKILL.md; supporting content is limited to references, scripts, and assets.
type Skill struct {
	Name  string      `json:"name"`
	Files []SkillFile `json:"files"`
}

type SkillFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	SHA256  string `json:"sha256"`
}

// MCPServer reserves the versioned field without permitting a connection
// shape. Non-empty values fail closed in v1.
type MCPServer struct{}

// LoadProfile reads exactly one explicitly selected, owner-only local profile.
// It performs no home-directory discovery and reads no other configuration.
func LoadProfile(profilePath string) (Profile, error) {
	canonical, err := canonicalSecureFile(profilePath, "runtime profile", true)
	if err != nil {
		return Profile{}, err
	}
	file, err := os.Open(canonical)
	if err != nil {
		return Profile{}, fmt.Errorf("open runtime profile: %w", err)
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil {
		return Profile{}, fmt.Errorf("inspect opened runtime profile: %w", err)
	}
	pathInfo, err := os.Lstat(canonical)
	if err != nil || pathInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(openedInfo, pathInfo) {
		return Profile{}, fmt.Errorf("runtime profile changed while it was opened")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxProfileBytes+1))
	if err != nil {
		return Profile{}, fmt.Errorf("read runtime profile: %w", err)
	}
	if len(raw) > maxProfileBytes {
		return Profile{}, fmt.Errorf("runtime profile exceeds %d bytes", maxProfileBytes)
	}
	afterRead, err := file.Stat()
	if err != nil || openedInfo.Size() != afterRead.Size() || !openedInfo.ModTime().Equal(afterRead.ModTime()) {
		return Profile{}, fmt.Errorf("runtime profile changed while it was read")
	}
	profile, err := DecodeProfile(raw)
	if err != nil {
		return Profile{}, err
	}
	return profile, nil
}

// DecodeProfile applies duplicate-key, unknown-field, canonical-order, digest,
// and size validation to an in-memory trusted profile document.
func DecodeProfile(raw []byte) (Profile, error) {
	if len(raw) > maxProfileBytes {
		return Profile{}, fmt.Errorf("runtime profile exceeds %d bytes", maxProfileBytes)
	}
	if err := validateRawJSONUnicode(raw); err != nil {
		return Profile{}, fmt.Errorf("runtime profile contains invalid Unicode: %w", err)
	}
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return Profile{}, fmt.Errorf("runtime profile contains invalid JSON: %w", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return Profile{}, fmt.Errorf("decode runtime profile: %w", err)
	}
	if err := requireExactKeys(top, "version", "profileId", "revision", "executables", "instruction", "skills", "mcpServers"); err != nil {
		return Profile{}, fmt.Errorf("runtime profile %w", err)
	}
	if err := validateProfileJSONShape(top); err != nil {
		return Profile{}, err
	}

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var profile Profile
	if err := decoder.Decode(&profile); err != nil {
		return Profile{}, fmt.Errorf("decode runtime profile: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Profile{}, fmt.Errorf("runtime profile must contain exactly one JSON object")
	}
	if err := validateProfile(profile); err != nil {
		return Profile{}, err
	}
	return profile, nil
}

func validateRawJSONUnicode(raw []byte) error {
	if !utf8.Valid(raw) {
		return fmt.Errorf("document is not valid UTF-8")
	}
	for index := 0; index < len(raw); index++ {
		if raw[index] != '"' {
			continue
		}
		index++
		for index < len(raw) && raw[index] != '"' {
			if raw[index] != '\\' {
				index++
				continue
			}
			index++
			if index >= len(raw) {
				return fmt.Errorf("unterminated JSON escape")
			}
			if raw[index] != 'u' {
				index++
				continue
			}
			value, next, err := decodeJSONUnicodeEscape(raw, index)
			if err != nil {
				return err
			}
			if value >= 0xd800 && value <= 0xdbff {
				if next+1 >= len(raw) || raw[next] != '\\' || raw[next+1] != 'u' {
					return fmt.Errorf("high surrogate is not followed by a low surrogate")
				}
				low, afterLow, err := decodeJSONUnicodeEscape(raw, next+1)
				if err != nil {
					return err
				}
				if low < 0xdc00 || low > 0xdfff {
					return fmt.Errorf("high surrogate is not followed by a low surrogate")
				}
				index = afterLow
				continue
			}
			if value >= 0xdc00 && value <= 0xdfff {
				return fmt.Errorf("low surrogate is missing a preceding high surrogate")
			}
			index = next
		}
	}
	return nil
}

func decodeJSONUnicodeEscape(raw []byte, uIndex int) (uint16, int, error) {
	if uIndex+4 >= len(raw) || raw[uIndex] != 'u' {
		return 0, 0, fmt.Errorf("truncated Unicode escape")
	}
	var value uint16
	for _, encoded := range raw[uIndex+1 : uIndex+5] {
		value <<= 4
		switch {
		case encoded >= '0' && encoded <= '9':
			value |= uint16(encoded - '0')
		case encoded >= 'a' && encoded <= 'f':
			value |= uint16(encoded-'a') + 10
		case encoded >= 'A' && encoded <= 'F':
			value |= uint16(encoded-'A') + 10
		default:
			return 0, 0, fmt.Errorf("invalid Unicode escape")
		}
	}
	return value, uIndex + 5, nil
}

// ComputeRevision returns the canonical profile revision. Revision itself is
// cleared before JSON marshaling, while ordered slices remain part of the hash.
func ComputeRevision(profile Profile) (string, error) {
	copy := profile
	copy.Revision = ""
	raw, err := json.Marshal(copy)
	if err != nil {
		return "", fmt.Errorf("encode canonical runtime profile: %w", err)
	}
	return digestBytes(raw), nil
}

// ComputeDigest returns the v1 digest form for inline profile artifacts.
func ComputeDigest(content []byte) string {
	return digestBytes(content)
}

func validateProfile(profile Profile) error {
	if profile.Version != ProfileVersionV1 {
		return fmt.Errorf("runtime profile version must be %q", ProfileVersionV1)
	}
	if !profileIDPattern.MatchString(profile.ProfileID) {
		return fmt.Errorf("runtime profile ID must be a lowercase DNS label")
	}
	if !digestPattern.MatchString(profile.Revision) {
		return fmt.Errorf("runtime profile revision must be a sha256 digest")
	}
	if profile.Executables == nil || len(profile.Executables) == 0 {
		return fmt.Errorf("runtime profile executables must contain at least one provider")
	}
	if profile.Skills == nil {
		return fmt.Errorf("runtime profile skills field is required")
	}
	if len(profile.Skills) > maxSkills {
		return fmt.Errorf("runtime profile contains more than %d skills", maxSkills)
	}
	if profile.MCPServers == nil {
		return fmt.Errorf("runtime profile mcpServers field is required")
	}
	if len(profile.MCPServers) != 0 {
		return fmt.Errorf("runtime profile MCP servers are unsupported until a trusted logical mapping is available")
	}
	if err := validateArtifact(profile.Instruction, maxInstructionSize, "instruction"); err != nil {
		return err
	}

	previousProvider := Provider("")
	seenProviders := make(map[Provider]struct{}, len(profile.Executables))
	for _, executable := range profile.Executables {
		if executable.Provider != ProviderCodex && executable.Provider != ProviderClaude {
			return fmt.Errorf("runtime profile executable provider is unsupported")
		}
		if _, duplicate := seenProviders[executable.Provider]; duplicate {
			return fmt.Errorf("runtime profile executable providers must be unique")
		}
		if previousProvider != "" && executable.Provider < previousProvider {
			return fmt.Errorf("runtime profile executable providers must be sorted")
		}
		seenProviders[executable.Provider] = struct{}{}
		previousProvider = executable.Provider
		if strings.TrimSpace(executable.Path) == "" || !filepath.IsAbs(executable.Path) || filepath.Clean(executable.Path) != executable.Path {
			return fmt.Errorf("runtime profile executable path must be absolute and normalized")
		}
		if !digestPattern.MatchString(executable.SHA256) {
			return fmt.Errorf("runtime profile executable digest must be sha256")
		}
		if executable.Version == "" || executable.Version != strings.TrimSpace(executable.Version) || !utf8.ValidString(executable.Version) || strings.ContainsRune(executable.Version, '\x00') || len(executable.Version) > 256 {
			return fmt.Errorf("runtime profile executable version is invalid")
		}
	}

	previousSkill := ""
	seenSkills := make(map[string]struct{}, len(profile.Skills))
	totalSkillBytes := 0
	totalSkillFiles := 0
	for _, skill := range profile.Skills {
		if !skillNamePattern.MatchString(skill.Name) {
			return fmt.Errorf("runtime profile skill name must be a lowercase DNS label")
		}
		foldedName := strings.ToLower(skill.Name)
		if _, duplicate := seenSkills[foldedName]; duplicate {
			return fmt.Errorf("runtime profile skill names contain a duplicate or case collision")
		}
		if previousSkill != "" && skill.Name < previousSkill {
			return fmt.Errorf("runtime profile skills must be sorted")
		}
		seenSkills[foldedName] = struct{}{}
		previousSkill = skill.Name
		if skill.Files == nil || len(skill.Files) == 0 {
			return fmt.Errorf("runtime profile skill %q has no files", skill.Name)
		}
		if len(skill.Files) > maxFilesPerSkill {
			return fmt.Errorf("runtime profile skill %q contains more than %d files", skill.Name, maxFilesPerSkill)
		}
		totalSkillFiles += len(skill.Files)
		if totalSkillFiles > maxTotalSkillFiles {
			return fmt.Errorf("runtime profile contains more than %d skill files", maxTotalSkillFiles)
		}
		seenFiles := make(map[string]struct{}, len(skill.Files))
		previousFile := ""
		hasEntrypoint := false
		for _, file := range skill.Files {
			normalized, err := normalizeSkillPath(file.Path)
			if err != nil {
				return fmt.Errorf("runtime profile skill %q: %w", skill.Name, err)
			}
			foldedPath := strings.ToLower(normalized)
			if _, duplicate := seenFiles[foldedPath]; duplicate {
				return fmt.Errorf("runtime profile skill %q contains a duplicate or case-colliding path", skill.Name)
			}
			if previousFile != "" && normalized < previousFile {
				return fmt.Errorf("runtime profile skill %q files must be sorted", skill.Name)
			}
			seenFiles[foldedPath] = struct{}{}
			previousFile = normalized
			if normalized == "SKILL.md" {
				hasEntrypoint = true
			}
			if err := validateArtifact(Artifact{Content: file.Content, SHA256: file.SHA256}, maxSkillFileSize, "skill file"); err != nil {
				return fmt.Errorf("runtime profile skill %q: %w", skill.Name, err)
			}
			totalSkillBytes += len(file.Content)
			if totalSkillBytes > maxSkillTotalSize {
				return fmt.Errorf("runtime profile skill content exceeds %d bytes", maxSkillTotalSize)
			}
		}
		if !hasEntrypoint {
			return fmt.Errorf("runtime profile skill %q must include SKILL.md", skill.Name)
		}
	}

	wantRevision, err := ComputeRevision(profile)
	if err != nil {
		return err
	}
	if profile.Revision != wantRevision {
		return fmt.Errorf("runtime profile revision does not match canonical contents")
	}
	return nil
}

func validateArtifact(artifact Artifact, maxSize int, label string) error {
	if !utf8.ValidString(artifact.Content) || strings.ContainsRune(artifact.Content, '\x00') {
		return fmt.Errorf("runtime profile %s must contain valid UTF-8 text without NUL bytes", label)
	}
	if len(artifact.Content) > maxSize {
		return fmt.Errorf("runtime profile %s exceeds %d bytes", label, maxSize)
	}
	if !digestPattern.MatchString(artifact.SHA256) || artifact.SHA256 != digestBytes([]byte(artifact.Content)) {
		return fmt.Errorf("runtime profile %s digest does not match content", label)
	}
	return nil
}

func normalizeSkillPath(value string) (string, error) {
	if value == "" || len(value) > maxSkillPathBytes || strings.ContainsRune(value, '\x00') || strings.Contains(value, `\`) || strings.HasPrefix(value, "/") {
		return "", fmt.Errorf("skill file path is invalid")
	}
	normalized := path.Clean(value)
	if normalized != value || normalized == "." || normalized == ".." || strings.HasPrefix(normalized, "../") {
		return "", fmt.Errorf("skill file path must be normalized and relative")
	}
	if normalized != "SKILL.md" &&
		!strings.HasPrefix(normalized, "references/") &&
		!strings.HasPrefix(normalized, "scripts/") &&
		!strings.HasPrefix(normalized, "assets/") {
		return "", fmt.Errorf("skill file path is outside the allowlisted roots")
	}
	for _, component := range strings.Split(normalized, "/") {
		if !skillPathPattern.MatchString(component) {
			return "", fmt.Errorf("skill file path components must use portable ASCII names")
		}
	}
	return normalized, nil
}

func requireExactKeys(object map[string]json.RawMessage, keys ...string) error {
	if len(object) != len(keys) {
		return fmt.Errorf("must contain exactly the documented fields")
	}
	for _, key := range keys {
		if _, exists := object[key]; !exists {
			return fmt.Errorf("field %q is required", key)
		}
	}
	return nil
}

func validateProfileJSONShape(top map[string]json.RawMessage) error {
	var executables []map[string]json.RawMessage
	if err := json.Unmarshal(top["executables"], &executables); err != nil {
		return fmt.Errorf("runtime profile executables must be an array of objects")
	}
	for _, executable := range executables {
		if err := requireExactKeys(executable, "provider", "path", "sha256", "version"); err != nil {
			return fmt.Errorf("runtime profile executable %w", err)
		}
	}
	var instruction map[string]json.RawMessage
	if err := json.Unmarshal(top["instruction"], &instruction); err != nil {
		return fmt.Errorf("runtime profile instruction must be an object")
	}
	if err := requireExactKeys(instruction, "content", "sha256"); err != nil {
		return fmt.Errorf("runtime profile instruction %w", err)
	}
	var skills []map[string]json.RawMessage
	if err := json.Unmarshal(top["skills"], &skills); err != nil {
		return fmt.Errorf("runtime profile skills must be an array of objects")
	}
	for _, skill := range skills {
		if err := requireExactKeys(skill, "name", "files"); err != nil {
			return fmt.Errorf("runtime profile skill %w", err)
		}
		var files []map[string]json.RawMessage
		if err := json.Unmarshal(skill["files"], &files); err != nil {
			return fmt.Errorf("runtime profile skill files must be an array of objects")
		}
		for _, file := range files {
			if err := requireExactKeys(file, "path", "content", "sha256"); err != nil {
				return fmt.Errorf("runtime profile skill file %w", err)
			}
		}
	}
	var mcpServers []json.RawMessage
	if err := json.Unmarshal(top["mcpServers"], &mcpServers); err != nil {
		return fmt.Errorf("runtime profile mcpServers must be an array")
	}
	return nil
}

func rejectDuplicateJSONKeys(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := validateUniqueJSONValue(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("multiple JSON values")
		}
		return err
	}
	return nil
}

func validateUniqueJSONValue(decoder *json.Decoder, depth int) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	if depth >= maxJSONDepth {
		return fmt.Errorf("JSON nesting exceeds the supported limit")
	}
	switch delimiter {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return fmt.Errorf("JSON object key is not a string")
			}
			if _, duplicate := seen[key]; duplicate {
				return fmt.Errorf("duplicate JSON object key %q", key)
			}
			seen[key] = struct{}{}
			if err := validateUniqueJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim('}') {
			return fmt.Errorf("invalid JSON object")
		}
	case '[':
		for decoder.More() {
			if err := validateUniqueJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim(']') {
			return fmt.Errorf("invalid JSON array")
		}
	default:
		return fmt.Errorf("unexpected JSON delimiter")
	}
	return nil
}

func canonicalSecureFile(filePath, label string, ownerOnly bool) (string, error) {
	if strings.TrimSpace(filePath) == "" || !filepath.IsAbs(filePath) {
		return "", fmt.Errorf("%s must be an absolute path", label)
	}
	clean := filepath.Clean(filePath)
	linkInfo, err := os.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", label, err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s must not be a symbolic link", label)
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", label, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s must be a regular file", label)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("%s must not be writable by group or other users", label)
	}
	if ownerOnly && info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s must be owner-only", label)
	}
	if err := validateParents(filepath.Dir(resolved), label); err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func canonicalPrivateDirectory(directory, label string) (string, error) {
	if strings.TrimSpace(directory) == "" || !filepath.IsAbs(directory) {
		return "", fmt.Errorf("%s must be an absolute path", label)
	}
	clean := filepath.Clean(directory)
	linkInfo, err := os.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", label, err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s must not be a symbolic link", label)
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", label, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", label, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s must be a directory", label)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s must be owner-only", label)
	}
	if err := validateParents(filepath.Dir(resolved), label); err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func validateParents(directory, label string) error {
	for current := filepath.Clean(directory); ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err != nil {
			return fmt.Errorf("inspect %s parent: %w", label, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("%s parent must be a directory", label)
		}
		if info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("%s parent must not be writable by group or other users", label)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
	}
}

func digestBytes(data []byte) string {
	digest := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(digest[:])
}
