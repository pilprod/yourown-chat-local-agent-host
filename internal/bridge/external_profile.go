package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/a2aproject/a2a-go/a2asrv"
)

const externalAgentProfileExtensionURI = "https://yourown.chat/a2a/extensions/external-agent-profile/v1"

var revisionDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

type externalAgentTool struct {
	Server string   `json:"server"`
	Allow  []string `json:"allow"`
}

type externalAgentProfile struct {
	Version     string              `json:"version"`
	Revision    string              `json:"revision"`
	Instruction string              `json:"instruction"`
	Tools       []externalAgentTool `json:"tools"`
}

type externalProfilePin struct {
	Revision string `json:"revision"`
	Digest   string `json:"digest"`
}

type invocationInstruction struct {
	Text    string
	Present bool
}

type internalDispatchContextKey struct{}

func withInternalDispatchTrust(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		ctx := context.WithValue(request.Context(), internalDispatchContextKey{}, true)
		next.ServeHTTP(writer, request.WithContext(ctx))
	})
}

func isInternalDispatch(ctx context.Context) bool {
	trusted, _ := ctx.Value(internalDispatchContextKey{}).(bool)
	return trusted
}

func parseExternalAgentProfile(ctx context.Context, reqCtx *a2asrv.RequestContext) (externalAgentProfile, bool, error) {
	if reqCtx.Message != nil && reqCtx.Message.Metadata != nil {
		if _, exists := reqCtx.Message.Metadata[externalAgentProfileExtensionURI]; exists {
			return externalAgentProfile{}, false, fmt.Errorf("external agent profile must be provided in request metadata, not message metadata")
		}
	}
	if reqCtx.Metadata == nil {
		return externalAgentProfile{}, false, nil
	}
	value, exists := reqCtx.Metadata[externalAgentProfileExtensionURI]
	if !exists {
		return externalAgentProfile{}, false, nil
	}
	if !isInternalDispatch(ctx) {
		return externalAgentProfile{}, false, fmt.Errorf("external agent profile is accepted only from the trusted connector")
	}

	object, ok := value.(map[string]any)
	if !ok {
		return externalAgentProfile{}, false, fmt.Errorf("external agent profile must be an object")
	}
	for _, field := range []string{"version", "revision", "instruction", "tools"} {
		if _, present := object[field]; !present {
			return externalAgentProfile{}, false, fmt.Errorf("external agent profile field %q is required", field)
		}
	}
	if len(object) != 4 {
		return externalAgentProfile{}, false, fmt.Errorf("external agent profile contains unknown fields")
	}
	if _, ok := object["tools"].([]any); !ok {
		return externalAgentProfile{}, false, fmt.Errorf("external agent profile tools must be an array")
	}

	raw, err := json.Marshal(object)
	if err != nil {
		return externalAgentProfile{}, false, fmt.Errorf("encode external agent profile: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var profile externalAgentProfile
	if err := decoder.Decode(&profile); err != nil {
		return externalAgentProfile{}, false, fmt.Errorf("external agent profile has invalid field types: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return externalAgentProfile{}, false, fmt.Errorf("external agent profile must contain exactly one object")
	}
	if profile.Version != "v1" {
		return externalAgentProfile{}, false, fmt.Errorf("external agent profile version must be v1")
	}
	if !revisionDigestPattern.MatchString(profile.Revision) {
		return externalAgentProfile{}, false, fmt.Errorf("external agent profile revision must be a lowercase SHA-256 digest")
	}
	if !utf8.ValidString(profile.Instruction) || strings.ContainsRune(profile.Instruction, '\x00') || len(profile.Instruction) > maxPromptBytes {
		return externalAgentProfile{}, false, fmt.Errorf("external agent profile instruction is invalid or exceeds the 1 MiB limit")
	}
	if err := validateExternalTools(profile.Tools); err != nil {
		return externalAgentProfile{}, false, err
	}
	if len(profile.Tools) != 0 {
		return externalAgentProfile{}, false, fmt.Errorf("external agent profile tools are not supported by this host")
	}
	return profile, true, nil
}

func validateExternalTools(tools []externalAgentTool) error {
	servers := make(map[string]struct{}, len(tools))
	previousServer := ""
	for index, tool := range tools {
		if tool.Server == "" || tool.Server != strings.TrimSpace(tool.Server) || len(tool.Server) > 253 {
			return fmt.Errorf("external agent profile tool server is invalid")
		}
		if _, duplicate := servers[tool.Server]; duplicate {
			return fmt.Errorf("external agent profile contains duplicate tool servers")
		}
		if index > 0 && tool.Server < previousServer {
			return fmt.Errorf("external agent profile tool servers must be sorted")
		}
		servers[tool.Server] = struct{}{}
		previousServer = tool.Server
		if len(tool.Allow) == 0 {
			return fmt.Errorf("external agent profile tool allowlist must not be empty")
		}
		seen := make(map[string]struct{}, len(tool.Allow))
		previousName := ""
		for allowIndex, name := range tool.Allow {
			if name == "" || name != strings.TrimSpace(name) || len(name) > 253 {
				return fmt.Errorf("external agent profile tool name is invalid")
			}
			if _, duplicate := seen[name]; duplicate {
				return fmt.Errorf("external agent profile contains duplicate tool names")
			}
			if allowIndex > 0 && name < previousName {
				return fmt.Errorf("external agent profile tool names must be sorted")
			}
			seen[name] = struct{}{}
			previousName = name
		}
	}
	return nil
}

func (profile externalAgentProfile) pin() externalProfilePin {
	raw, err := json.Marshal(profile)
	if err != nil {
		panic(err)
	}
	digest := sha256.Sum256(raw)
	return externalProfilePin{Revision: profile.Revision, Digest: hex.EncodeToString(digest[:])}
}

func resolveExternalAgentProfile(previousSessionID string, pinned externalProfilePin, pinKnown bool, requested externalAgentProfile, present bool) (invocationInstruction, externalProfilePin, bool, error) {
	if pinKnown {
		if !present {
			return invocationInstruction{}, externalProfilePin{}, false, fmt.Errorf("external agent profile is required for this context")
		}
		requestedPin := requested.pin()
		if requestedPin != pinned {
			return invocationInstruction{}, externalProfilePin{}, false, fmt.Errorf("external agent profile revision or contents changed within this context")
		}
		return invocationInstruction{Text: requested.Instruction, Present: true}, requestedPin, false, nil
	}
	if previousSessionID != "" && present {
		return invocationInstruction{}, externalProfilePin{}, false, fmt.Errorf("this context predates external agent profiles; use a new context ID")
	}
	if !present {
		return invocationInstruction{}, externalProfilePin{}, false, nil
	}
	requestedPin := requested.pin()
	return invocationInstruction{Text: requested.Instruction, Present: true}, requestedPin, true, nil
}

// rejectDuplicateJSONFields rejects ambiguous JSON objects before the A2A SDK
// decodes them into maps, where duplicate profile keys would otherwise be lost.
func rejectDuplicateJSONFields(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Body == nil {
			next.ServeHTTP(writer, request)
			return
		}
		body, err := io.ReadAll(request.Body)
		if err != nil {
			var sizeError *http.MaxBytesError
			if errors.As(err, &sizeError) {
				http.Error(writer, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(writer, "invalid JSON request", http.StatusBadRequest)
			return
		}
		_ = request.Body.Close()
		request.Body = io.NopCloser(bytes.NewReader(body))
		if len(bytes.TrimSpace(body)) != 0 {
			decoder := json.NewDecoder(bytes.NewReader(body))
			decoder.UseNumber()
			if err := validateUniqueJSONValue(decoder); err != nil {
				http.Error(writer, "invalid JSON request", http.StatusBadRequest)
				return
			}
			if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
				http.Error(writer, "invalid JSON request", http.StatusBadRequest)
				return
			}
		}
		next.ServeHTTP(writer, request)
	})
}

func validateUniqueJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delimiter {
	case '{':
		seen := map[string]struct{}{}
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
			if err := validateUniqueJSONValue(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim('}') {
			return fmt.Errorf("invalid JSON object")
		}
	case '[':
		for decoder.More() {
			if err := validateUniqueJSONValue(decoder); err != nil {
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

func externalProfileCapabilityParams() map[string]any {
	// Keep this exact: kagent lifecycle validates the capability before it
	// dispatches a higher-priority instruction to a connected runtime.
	return map[string]any{"version": "v1", "instruction": true, "tools": false}
}
