// Package managed validates the local-owner boundary and defines the
// transport-neutral desired-state/reconcile domain for a future managed
// external Worker. It deliberately contains no cluster lifecycle protocol,
// enrollment transport, credentials, endpoints, commands, or WorkloadSpec
// wire-shadow types.
package managed

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

const (
	ConfigVersionV3  = "v3"
	maxConfigBytes   = 1 << 20
	maxJSONDepth     = 32
	maxCapacities    = 128
	maxCapacitySlots = 1000
	// One external-provider ConnectHello declares at most 256 slots. The MVP
	// persists one registration, so larger local plans require registration
	// sharding rather than silently truncating the declaration.
	maxSingleRegistrationSlots = 256
	maxCapacityIDLen           = 58
	maxSlotProfileIDBytes      = 253
)

var (
	capacityIDPattern    = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,56}[a-z0-9])?$`)
	slotProfileIDPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._~-]{0,251}[A-Za-z0-9])?$`)
)

// Config is an owner-controlled, node-local capacity declaration. Every JSON
// field is required. The absence of connection and command fields is a
// security boundary rather than an incomplete transport definition.
type Config struct {
	Version    string     `json:"version"`
	Capacities []Capacity `json:"capacities"`
}

// Capacity advertises locally available execution inventory. Runtime is an
// offered capability and Launcher is a local-owner policy; neither selects
// cluster-owned agent desired state. Root is a plan root only: doctor does not
// create or inspect it.
type Capacity struct {
	ID            string               `json:"id"`
	Runtime       materialize.Provider `json:"runtime"`
	Launcher      runner.Mode          `json:"launcher"`
	SlotProfileID string               `json:"slotProfileId"`
	Slots         int                  `json:"slots"`
	Root          string               `json:"root"`
}

// LoadConfig reads one explicitly selected owner-only local configuration.
// It performs no home-directory or environment discovery.
func LoadConfig(configPath string) (Config, error) {
	raw, err := readOwnerFile(configPath)
	if err != nil {
		return Config{}, err
	}
	return DecodeConfig(raw)
}

// DecodeConfig applies strict field, duplicate-key, Unicode, size, and
// canonical-order validation to an in-memory managed owner configuration.
func DecodeConfig(raw []byte) (Config, error) {
	if len(raw) > maxConfigBytes {
		return Config{}, fmt.Errorf("managed owner config exceeds %d bytes", maxConfigBytes)
	}
	if !utf8.Valid(raw) {
		return Config{}, fmt.Errorf("managed owner config is not valid UTF-8")
	}
	if err := rejectInvalidUnicodeEscapes(raw); err != nil {
		return Config{}, fmt.Errorf("managed owner config contains invalid Unicode: %w", err)
	}
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return Config{}, fmt.Errorf("managed owner config contains invalid JSON: %w", err)
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return Config{}, fmt.Errorf("decode managed owner config: %w", err)
	}
	if err := requireExactKeys(top, "version", "capacities"); err != nil {
		return Config{}, fmt.Errorf("managed owner config %w", err)
	}
	var version string
	if err := json.Unmarshal(top["version"], &version); err != nil || version != ConfigVersionV3 {
		return Config{}, fmt.Errorf("managed owner config version must be %q; earlier versions are not reinterpreted", ConfigVersionV3)
	}
	var capacities []map[string]json.RawMessage
	if err := json.Unmarshal(top["capacities"], &capacities); err != nil {
		return Config{}, fmt.Errorf("managed owner config capacities must be an array of objects")
	}
	for _, capacity := range capacities {
		if err := requireExactKeys(capacity, "id", "runtime", "launcher", "slotProfileId", "slots", "root"); err != nil {
			return Config{}, fmt.Errorf("managed owner capacity %w", err)
		}
	}

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var config Config
	if err := decoder.Decode(&config); err != nil {
		return Config{}, fmt.Errorf("decode managed owner config: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("managed owner config must contain exactly one JSON object")
	}
	if err := validateConfig(config); err != nil {
		return Config{}, err
	}
	return config, nil
}

func validateConfig(config Config) error {
	if config.Version != ConfigVersionV3 {
		return fmt.Errorf("managed owner config version must be %q; earlier versions are not reinterpreted", ConfigVersionV3)
	}
	if config.Capacities == nil || len(config.Capacities) == 0 {
		return fmt.Errorf("managed owner config must contain at least one capacity")
	}
	if len(config.Capacities) > maxCapacities {
		return fmt.Errorf("managed owner config contains more than %d capacities", maxCapacities)
	}

	previousID := ""
	totalSlots := 0
	for _, capacity := range config.Capacities {
		if len(capacity.ID) > maxCapacityIDLen || !capacityIDPattern.MatchString(capacity.ID) {
			return fmt.Errorf("managed owner capacity ID must be a lowercase DNS label no longer than %d characters", maxCapacityIDLen)
		}
		if previousID != "" && capacity.ID <= previousID {
			return fmt.Errorf("managed owner capacities must have sorted unique IDs")
		}
		previousID = capacity.ID
		if capacity.Runtime != materialize.ProviderCodex && capacity.Runtime != materialize.ProviderClaude {
			return fmt.Errorf("managed owner capacity %q runtime must be %q or %q", capacity.ID, materialize.ProviderCodex, materialize.ProviderClaude)
		}
		if capacity.Launcher != runner.ModeNative && capacity.Launcher != runner.ModeDocker {
			return fmt.Errorf("managed owner capacity %q launcher must be %q or %q", capacity.ID, runner.ModeNative, runner.ModeDocker)
		}
		if len(capacity.SlotProfileID) > maxSlotProfileIDBytes || !slotProfileIDPattern.MatchString(capacity.SlotProfileID) {
			return fmt.Errorf("managed owner capacity %q slot profile ID must satisfy the external-provider identity grammar and contain at most %d bytes", capacity.ID, maxSlotProfileIDBytes)
		}
		if capacity.Slots < 1 || capacity.Slots > maxCapacitySlots {
			return fmt.Errorf("managed owner capacity %q advertised slots must be between 1 and %d", capacity.ID, maxCapacitySlots)
		}
		totalSlots += capacity.Slots
		if totalSlots > maxSingleRegistrationSlots {
			return fmt.Errorf("managed owner config advertises %d slots; the single-registration MVP supports at most %d, and larger capacities require registration sharding", totalSlots, maxSingleRegistrationSlots)
		}
		if err := validateAbsoluteNormalizedPath(capacity.Root, "root", capacity.ID, true); err != nil {
			return err
		}
	}
	for left := 0; left < len(config.Capacities); left++ {
		for right := left + 1; right < len(config.Capacities); right++ {
			leftRoot := config.Capacities[left].Root
			rightRoot := config.Capacities[right].Root
			if leftRoot == rightRoot {
				continue
			}
			if pathContains(leftRoot, rightRoot) || pathContains(rightRoot, leftRoot) {
				return fmt.Errorf("managed owner capacity roots must be equal or non-overlapping")
			}
		}
	}
	return nil
}

func pathContains(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	if err != nil || relative == "." || filepath.IsAbs(relative) {
		return false
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func validateAbsoluteNormalizedPath(value, field, capacityID string, rejectFilesystemRoot bool) error {
	if strings.TrimSpace(value) == "" || !filepath.IsAbs(value) || filepath.Clean(value) != value {
		return fmt.Errorf("managed owner capacity %q %s must be an absolute normalized path", capacityID, field)
	}
	if strings.ContainsRune(value, '\x00') {
		return fmt.Errorf("managed owner capacity %q %s contains an invalid path character", capacityID, field)
	}
	if rejectFilesystemRoot && filepath.Clean(value) == string(filepath.Separator) {
		return fmt.Errorf("managed owner capacity %q root must not be the filesystem root", capacityID)
	}
	return nil
}

func readOwnerFile(filePath string) ([]byte, error) {
	return readStableOwnerFile(filePath, "managed owner config", maxConfigBytes)
}

func readStableOwnerFile(filePath, label string, maxBytes int64) ([]byte, error) {
	if strings.TrimSpace(filePath) == "" || !filepath.IsAbs(filePath) || filepath.Clean(filePath) != filePath {
		return nil, fmt.Errorf("%s path must be absolute and normalized", label)
	}
	linkInfo, err := os.Lstat(filePath)
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", label, err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s must not be a symbolic link", label)
	}
	resolved, err := filepath.EvalSymlinks(filePath)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", label, err)
	}
	file, err := os.Open(resolved)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", label, err)
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect opened %s: %w", label, err)
	}
	pathInfo, err := os.Lstat(resolved)
	if err != nil || pathInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(openedInfo, pathInfo) {
		return nil, fmt.Errorf("%s changed while it was opened", label)
	}
	if !openedInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", label)
	}
	if openedInfo.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must be owner-only", label)
	}
	if err := validateOwnerFileParents(filepath.Dir(resolved), label); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", label, err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", label, maxBytes)
	}
	afterRead, err := file.Stat()
	if err != nil || openedInfo.Size() != afterRead.Size() || !openedInfo.ModTime().Equal(afterRead.ModTime()) {
		return nil, fmt.Errorf("%s changed while it was read", label)
	}
	pathAfterRead, err := os.Lstat(resolved)
	if err != nil || pathAfterRead.Mode()&os.ModeSymlink != 0 || !os.SameFile(openedInfo, pathAfterRead) || openedInfo.Mode() != pathAfterRead.Mode() || openedInfo.Size() != pathAfterRead.Size() || !openedInfo.ModTime().Equal(pathAfterRead.ModTime()) {
		return nil, fmt.Errorf("%s path changed while it was read", label)
	}
	return raw, nil
}

func validateOwnerFileParents(directory, label string) error {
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

func rejectInvalidUnicodeEscapes(raw []byte) error {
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
			value, next, err := decodeUnicodeEscape(raw, index)
			if err != nil {
				return err
			}
			if value >= 0xd800 && value <= 0xdbff {
				if next+1 >= len(raw) || raw[next] != '\\' || raw[next+1] != 'u' {
					return fmt.Errorf("high surrogate is not followed by a low surrogate")
				}
				low, afterLow, err := decodeUnicodeEscape(raw, next+1)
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

func decodeUnicodeEscape(raw []byte, uIndex int) (uint16, int, error) {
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
