package managedconfig

import (
	"strings"
	"testing"
)

func TestValidateKagentCodexPortableV2AcceptsCanonicalSelection(t *testing.T) {
	raw := []byte(`{"version":"v2","runtime":"codex","root":{"templateName":"agent-one","description":"Coding agent","instruction":"Stay scoped.","model":{"provider":"OpenAI","name":"gpt-5.6-sol","reasoningEffort":"ultra","serviceTier":"fast"}}}`)
	if err := ValidateKagentCodexPortableV2(raw); err != nil {
		t.Fatalf("ValidateKagentCodexPortableV2() error = %v", err)
	}
}

func TestValidateKagentCodexPortableV2AcceptsOwnerRepositoryPinnedSkills(t *testing.T) {
	raw := []byte(strings.Replace(validKagentCodexPortableConfig(), `}}}`, `},"skills":[{"name":"review","source":{"oci":"registry.example/runtime/skills/review@sha256:`+strings.Repeat("a", 64)+`"}}]}}`, 1))
	if err := ValidateKagentCodexPortableV2ForRepositoryPrefix(raw, "registry.example/runtime/skills/"); err != nil {
		t.Fatalf("ValidateKagentCodexPortableV2ForRepositoryPrefix() error = %v", err)
	}
	if err := ValidateKagentCodexPortableV2(raw); err == nil || !strings.Contains(err.Error(), "owner-approved OCI repository prefix") {
		t.Fatalf("unbound validator accepted skill repository authority: %v", err)
	}
}

func TestValidateKagentCodexPortableV2RejectsUnsafeSkillSources(t *testing.T) {
	base := validKagentCodexPortableConfig()
	tests := []struct {
		name   string
		source string
		prefix string
		want   string
	}{
		{name: "foreign repository same registry", source: `{"oci":"registry.example/sibling/skills/review@sha256:` + strings.Repeat("a", 64) + `"}`, prefix: "registry.example/runtime/skills/", want: "not allowed"},
		{name: "mutable reference", source: `{"oci":"registry.example/runtime/skills/review:latest"}`, prefix: "registry.example/runtime/skills/", want: "digest-pinned"},
		{name: "source path", source: `{"oci":"registry.example/runtime/skills/review@sha256:` + strings.Repeat("a", 64) + `","path":"skills/review"}`, prefix: "registry.example/runtime/skills/", want: "invalid"},
		{name: "Git URL", source: `{"git":{"url":"https://example.com/review","commit":"` + strings.Repeat("a", 40) + `"}}`, prefix: "registry.example/runtime/skills/", want: "invalid"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw := []byte(strings.Replace(base, `}}}`, `},"skills":[{"name":"review","source":`+test.source+`}]}}`, 1))
			if err := ValidateKagentCodexPortableV2ForRepositoryPrefix(raw, test.prefix); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ValidateKagentCodexPortableV2ForRepositoryPrefix() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestValidateKagentCodexPortableV2RejectsClusterPrivateAuthority(t *testing.T) {
	base := validKagentCodexPortableConfig()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "numeric private v1", raw: `{"version":1,"codex_executable":"/tmp/codex"}`, want: "invalid"},
		{name: "executable", raw: strings.Replace(base, `"root":`, `"codexExecutable":"/tmp/codex","root":`, 1), want: "invalid"},
		{name: "argv", raw: strings.Replace(base, `"root":`, `"argv":["--danger"],"root":`, 1), want: "invalid"},
		{name: "credential", raw: strings.Replace(base, `"root":`, `"credential":"secret","root":`, 1), want: "invalid"},
		{name: "network", raw: strings.Replace(base, `"root":`, `"networkAccess":"enabled","root":`, 1), want: "invalid"},
		{name: "wrong runtime", raw: strings.Replace(base, `"runtime":"codex"`, `"runtime":"claude"`, 1), want: "runtime contract"},
		{name: "wrong provider", raw: strings.Replace(base, `"provider":"OpenAI"`, `"provider":"Anthropic"`, 1), want: "model contract"},
		{name: "unknown effort", raw: strings.Replace(base, `"reasoningEffort":"ultra"`, `"reasoningEffort":"enormous"`, 1), want: "reasoning effort"},
		{name: "unknown tier", raw: strings.Replace(base, `"serviceTier":"fast"`, `"serviceTier":"priority"`, 1), want: "service tier"},
		{name: "MCP capability", raw: strings.Replace(base, `}}}`, `},"mcpGrants":[{"id":"mcp-`+strings.Repeat("a", 64)+`","tools":["lookup"]}]}}`, 1), want: "not materialized"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateKagentCodexPortableV2([]byte(test.raw)); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ValidateKagentCodexPortableV2() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestValidateKagentCodexPortableV2RejectsAmbiguousAndNonCanonicalJSON(t *testing.T) {
	base := validKagentCodexPortableConfig()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "duplicate", raw: strings.Replace(base, `{"version":"v2"`, `{"version":"v2","version":"v2"`, 1), want: "duplicate JSON object key"},
		{name: "nested duplicate", raw: strings.Replace(base, `"provider":"OpenAI"`, `"provider":"OpenAI","provider":"OpenAI"`, 1), want: "duplicate JSON object key"},
		{name: "noncanonical", raw: " " + base, want: "canonical JSON"},
		{name: "trailing", raw: base + `{}`, want: "multiple JSON values"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateKagentCodexPortableV2([]byte(test.raw)); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ValidateKagentCodexPortableV2() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func validKagentCodexPortableConfig() string {
	return `{"version":"v2","runtime":"codex","root":{"templateName":"agent-one","instruction":"Stay scoped.","model":{"provider":"OpenAI","name":"gpt-5.6-sol","reasoningEffort":"ultra","serviceTier":"fast"}}}`
}
