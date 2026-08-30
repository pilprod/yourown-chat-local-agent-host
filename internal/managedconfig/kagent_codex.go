// Package managedconfig validates cluster-supplied declarative runtime
// configuration without granting it executable, argv, path, or environment
// authority.
package managedconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	kagentCodexVersion = "v2"
	maximumConfigBytes = 96 << 10
	maximumJSONDepth   = 64
)

var (
	templateNamePattern = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9.]*[a-z0-9])?$`)
	effortPattern       = regexp.MustCompile(`^(?:none|minimal|low|medium|high|xhigh|max|ultra)$`)
	ociDigestPattern    = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)
	registryHostPattern = regexp.MustCompile(`^(?:localhost|[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?)(?::[1-9][0-9]{0,4})?$`)
	ociRepositoryPart   = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`)
)

type kagentCodexPortableConfig struct {
	Version string           `json:"version"`
	Runtime string           `json:"runtime"`
	Root    kagentCodexAgent `json:"root"`
}

type kagentCodexAgent struct {
	TemplateName string            `json:"templateName"`
	Description  string            `json:"description,omitempty"`
	Instruction  string            `json:"instruction,omitempty"`
	Model        kagentCodexModel  `json:"model"`
	MCPGrants    []json.RawMessage `json:"mcpGrants,omitempty"`
	Skills       []kagentSkill     `json:"skills,omitempty"`
	Plugins      []json.RawMessage `json:"plugins,omitempty"`
	SharedAgents []json.RawMessage `json:"sharedAgents,omitempty"`
}

type kagentSkill struct {
	Name   string            `json:"name"`
	Source kagentSkillSource `json:"source"`
}

type kagentSkillSource struct {
	OCI string `json:"oci"`
}

type kagentCodexModel struct {
	Provider        string `json:"provider"`
	Name            string `json:"name"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	ServiceTier     string `json:"serviceTier,omitempty"`
}

// ValidateKagentCodexPortableV2 accepts only the controller's canonical,
// credential-free portable Codex revision. The local owner selects the
// adapter executable, Codex executable, argv, paths, provider home,
// credentials, and network ceiling separately. The unbound validator keeps
// every declarative resource fail-closed; the repository-bound variant below
// permits only standalone, digest-pinned OCI skills.
func ValidateKagentCodexPortableV2(raw []byte) error {
	return validateKagentPortableV2(raw, "codex", "OpenAI", "")
}

// ValidateKagentCodexPortableV2ForRepositoryPrefix permits only standalone
// digest-pinned OCI skills below the exact repository prefix already approved
// by local owner policy for this slot. No repository authority is read from cluster config.
func ValidateKagentCodexPortableV2ForRepositoryPrefix(raw []byte, allowedRepositoryPrefix string) error {
	return validateKagentPortableV2(raw, "codex", "OpenAI", allowedRepositoryPrefix)
}

// ValidateKagentClaudePortableV2 accepts only the shared compiler's canonical,
// credential-free Claude revision. The local owner supplies the pinned
// kagent-claude adapter, Claude executable, auth home, workspace, and argv.
func ValidateKagentClaudePortableV2(raw []byte) error {
	return validateKagentPortableV2(raw, "claude", "Anthropic", "")
}

// ValidateKagentClaudePortableV2ForRepositoryPrefix applies the same standalone OCI
// skill contract as Codex while preserving Claude's model restrictions.
func ValidateKagentClaudePortableV2ForRepositoryPrefix(raw []byte, allowedRepositoryPrefix string) error {
	return validateKagentPortableV2(raw, "claude", "Anthropic", allowedRepositoryPrefix)
}

func validateKagentPortableV2(raw []byte, wantRuntime, wantProvider, allowedRepositoryPrefix string) error {
	if len(raw) == 0 || len(raw) > maximumConfigBytes || !utf8.Valid(raw) {
		return fmt.Errorf("kagent %s portable config is invalid", wantRuntime)
	}
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return fmt.Errorf("kagent %s portable config contains invalid JSON: %w", wantRuntime, err)
	}

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var config kagentCodexPortableConfig
	if err := decoder.Decode(&config); err != nil {
		return fmt.Errorf("kagent %s portable config is invalid", wantRuntime)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("kagent %s portable config is invalid", wantRuntime)
	}
	if config.Version != kagentCodexVersion || config.Runtime != wantRuntime {
		return fmt.Errorf("kagent %s portable runtime contract is invalid", wantRuntime)
	}
	if len(config.Root.TemplateName) > 253 || !templateNamePattern.MatchString(config.Root.TemplateName) {
		return fmt.Errorf("kagent %s portable template identity is invalid", wantRuntime)
	}
	if config.Root.Model.Provider != wantProvider || unsafeIdentifier(config.Root.Model.Name, 256) {
		return fmt.Errorf("kagent %s portable model contract is invalid", wantRuntime)
	}
	if wantRuntime == "claude" && (config.Root.Model.ReasoningEffort != "" || config.Root.Model.ServiceTier != "") {
		return fmt.Errorf("kagent Claude portable effort and service tier are unsupported")
	}
	if config.Root.Model.ReasoningEffort != "" && !effortPattern.MatchString(config.Root.Model.ReasoningEffort) {
		return fmt.Errorf("kagent Codex portable reasoning effort is invalid")
	}
	if config.Root.Model.ServiceTier != "" && config.Root.Model.ServiceTier != "fast" {
		return fmt.Errorf("kagent Codex portable service tier is invalid")
	}
	if len(config.Root.MCPGrants) != 0 || len(config.Root.Plugins) != 0 || len(config.Root.SharedAgents) != 0 {
		return fmt.Errorf("kagent %s portable declarative resources are not materialized locally", wantRuntime)
	}
	if err := validateStandaloneSkills(config.Root.Skills, allowedRepositoryPrefix); err != nil {
		return fmt.Errorf("kagent %s portable skills are invalid: %w", wantRuntime, err)
	}
	canonical, err := json.Marshal(config)
	if err != nil || !bytes.Equal(raw, canonical) {
		return fmt.Errorf("kagent %s portable config must be canonical JSON", wantRuntime)
	}
	return nil
}

func validateStandaloneSkills(skills []kagentSkill, allowedRepositoryPrefix string) error {
	if len(skills) == 0 {
		return nil
	}
	if err := validateOCIRepositoryPrefix(allowedRepositoryPrefix); err != nil {
		return fmt.Errorf("local owner-approved OCI repository prefix is required: %w", err)
	}
	previous := ""
	for _, skill := range skills {
		if invalidSkillName(skill.Name) {
			return fmt.Errorf("skill name %q is invalid", skill.Name)
		}
		if previous != "" && previous >= skill.Name {
			return fmt.Errorf("skills must be sorted and unique")
		}
		previous = skill.Name
		if !ociDigestPattern.MatchString(skill.Source.OCI) {
			return fmt.Errorf("skill %q source must be digest-pinned OCI", skill.Name)
		}
		repository, err := OCIRepository(skill.Source.OCI)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(repository, allowedRepositoryPrefix) || len(repository) == len(allowedRepositoryPrefix) {
			return fmt.Errorf("skill %q repository %q is not allowed by local owner policy", skill.Name, repository)
		}
	}
	return nil
}

func invalidSkillName(value string) bool {
	return value == "" || len(value) > 128 || value == "." || value == ".." || strings.ContainsAny(value, `/\\`) ||
		strings.IndexFunc(value, func(character rune) bool { return character < 0x20 || character == 0x7f }) >= 0
}

// OCIRepository returns the normalized repository name for one digest-pinned
// OCI reference. It contains no network resolution and grants no new authority.
func OCIRepository(reference string) (string, error) {
	if !ociDigestPattern.MatchString(reference) {
		return "", fmt.Errorf("OCI reference must be digest-pinned")
	}
	repository, _, _ := strings.Cut(reference, "@sha256:")
	return normalizeOCIRepository(repository)
}

// SkillRepositoryPrefixForRuntimeImage derives the only skill namespace a
// local owner grants by pinning a runtime image: subrepositories below
// <runtime-repository>/skills/. Sibling repositories remain unauthorized.
func SkillRepositoryPrefixForRuntimeImage(reference string) (string, error) {
	repository, err := OCIRepository(reference)
	if err != nil {
		return "", err
	}
	return repository + "/skills/", nil
}

func normalizeOCIRepository(repository string) (string, error) {
	if repository == "" || repository != strings.ToLower(repository) || strings.ContainsAny(repository, `\\?#`) {
		return "", fmt.Errorf("OCI repository must be lowercase and canonical")
	}
	parts := strings.Split(repository, "/")
	registry := "registry-1.docker.io"
	if strings.Contains(parts[0], ".") || strings.Contains(parts[0], ":") || parts[0] == "localhost" {
		registry = parts[0]
		parts = parts[1:]
		if !registryHostPattern.MatchString(registry) {
			return "", fmt.Errorf("OCI registry host is invalid")
		}
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("OCI repository path is required")
	}
	if registry == "registry-1.docker.io" && len(parts) == 1 {
		parts = append([]string{"library"}, parts...)
	}
	for _, part := range parts {
		if !ociRepositoryPart.MatchString(part) {
			return "", fmt.Errorf("OCI repository path is invalid")
		}
	}
	return registry + "/" + strings.Join(parts, "/"), nil
}

func validateOCIRepositoryPrefix(prefix string) error {
	if !strings.HasSuffix(prefix, "/") || len(prefix) < 2 {
		return fmt.Errorf("OCI repository prefix must end with '/'")
	}
	repository := strings.TrimSuffix(prefix, "/")
	normalized, err := normalizeOCIRepository(repository)
	if err != nil {
		return err
	}
	if normalized != repository {
		return fmt.Errorf("OCI repository prefix is not canonical")
	}
	return nil
}

func unsafeIdentifier(value string, maximum int) bool {
	return value == "" || len(value) > maximum || strings.IndexFunc(value, func(character rune) bool {
		return unicode.IsControl(character) || unicode.IsSpace(character)
	}) >= 0
}

func rejectDuplicateJSONKeys(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := validateUniqueJSONValue(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("multiple JSON values")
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
	if depth >= maximumJSONDepth {
		return fmt.Errorf("JSON nesting is too deep")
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
				return fmt.Errorf("JSON object key is invalid")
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
		return fmt.Errorf("invalid JSON delimiter")
	}
	return nil
}
