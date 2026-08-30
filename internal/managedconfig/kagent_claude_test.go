package managedconfig

import (
	"strings"
	"testing"
)

func TestValidateKagentClaudePortableV2AcceptsOnlyCanonicalSelection(t *testing.T) {
	raw := []byte(validKagentClaudePortableConfig())
	if err := ValidateKagentClaudePortableV2(raw); err != nil {
		t.Fatalf("ValidateKagentClaudePortableV2() error = %v", err)
	}
}

func TestValidateKagentClaudePortableV2AcceptsSameOwnerRepositorySkillContract(t *testing.T) {
	raw := []byte(strings.Replace(validKagentClaudePortableConfig(), `}}}`, `},"skills":[{"name":"review","source":{"oci":"registry.example/runtime/skills/review@sha256:`+strings.Repeat("b", 64)+`"}}]}}`, 1))
	if err := ValidateKagentClaudePortableV2ForRepositoryPrefix(raw, "registry.example/runtime/skills/"); err != nil {
		t.Fatalf("ValidateKagentClaudePortableV2ForRepositoryPrefix() error = %v", err)
	}
	foreign := []byte(strings.Replace(string(raw), "registry.example/runtime/skills", "registry.example/sibling/skills", 1))
	if err := ValidateKagentClaudePortableV2ForRepositoryPrefix(foreign, "registry.example/runtime/skills/"); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("foreign repository error = %v", err)
	}
}

func TestValidateKagentClaudePortableV2RejectsClusterPrivateAuthority(t *testing.T) {
	base := validKagentClaudePortableConfig()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "executable", raw: strings.Replace(base, `"root":`, `"claudeExecutable":"/tmp/claude","root":`, 1), want: "invalid"},
		{name: "provider home", raw: strings.Replace(base, `"root":`, `"claudeHome":"/tmp/.claude","root":`, 1), want: "invalid"},
		{name: "workspace", raw: strings.Replace(base, `"root":`, `"workspace":"/tmp/work","root":`, 1), want: "invalid"},
		{name: "argv", raw: strings.Replace(base, `"root":`, `"argv":["--dangerously-skip-permissions"],"root":`, 1), want: "invalid"},
		{name: "credential", raw: strings.Replace(base, `"root":`, `"credential":"secret","root":`, 1), want: "invalid"},
		{name: "wrong runtime", raw: strings.Replace(base, `"runtime":"claude"`, `"runtime":"codex"`, 1), want: "runtime contract"},
		{name: "wrong provider", raw: strings.Replace(base, `"provider":"Anthropic"`, `"provider":"OpenAI"`, 1), want: "model contract"},
		{name: "reasoning effort", raw: strings.Replace(base, `"name":"claude-sonnet-4-6"`, `"name":"claude-sonnet-4-6","reasoningEffort":"high"`, 1), want: "unsupported"},
		{name: "service tier", raw: strings.Replace(base, `"name":"claude-sonnet-4-6"`, `"name":"claude-sonnet-4-6","serviceTier":"fast"`, 1), want: "unsupported"},
		{name: "MCP capability", raw: strings.Replace(base, `}}}`, `},"mcpGrants":[{"id":"mcp-`+strings.Repeat("a", 64)+`","tools":["lookup"]}]}}`, 1), want: "not materialized"},
		{name: "skills", raw: strings.Replace(base, `}}}`, `},"skills":[{"name":"review"}]}}`, 1), want: "owner-approved OCI repository prefix"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateKagentClaudePortableV2([]byte(test.raw)); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ValidateKagentClaudePortableV2() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestValidateKagentClaudePortableV2RejectsAmbiguousAndNonCanonicalJSON(t *testing.T) {
	base := validKagentClaudePortableConfig()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "duplicate", raw: strings.Replace(base, `{"version":"v2"`, `{"version":"v2","version":"v2"`, 1), want: "duplicate JSON object key"},
		{name: "noncanonical", raw: " " + base, want: "canonical JSON"},
		{name: "trailing", raw: base + `{}`, want: "multiple JSON values"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateKagentClaudePortableV2([]byte(test.raw)); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ValidateKagentClaudePortableV2() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func validKagentClaudePortableConfig() string {
	return `{"version":"v2","runtime":"claude","root":{"templateName":"agent-one","instruction":"Stay scoped.","model":{"provider":"Anthropic","name":"claude-sonnet-4-6"}}}`
}
