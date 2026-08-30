package materialize

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDecodeProfileAcceptsCanonicalV1(t *testing.T) {
	profile := decodeTestProfile(t)
	raw := encodeProfileForTest(t, profile)
	decoded, err := DecodeProfile(raw)
	if err != nil {
		t.Fatalf("DecodeProfile() error = %v", err)
	}
	if decoded.Revision != profile.Revision || decoded.ProfileID != profile.ProfileID {
		t.Fatalf("decoded profile = %#v", decoded)
	}
}

func TestDecodeProfileRejectsMalformedSpoofedOrNonCanonicalInput(t *testing.T) {
	base := decodeTestProfile(t)
	baseRaw := string(encodeProfileForTest(t, base))

	tests := []struct {
		name string
		raw  func() []byte
		want string
	}{
		{
			name: "invalid UTF-8 bytes",
			raw: func() []byte {
				raw := []byte(baseRaw)
				raw[len(raw)/2] = 0xff
				return raw
			},
			want: "not valid UTF-8",
		},
		{
			name: "unpaired high surrogate",
			raw: func() []byte {
				return []byte(strings.Replace(baseRaw, "safe instruction", `\ud800`, 1))
			},
			want: "high surrogate",
		},
		{
			name: "unpaired low surrogate",
			raw: func() []byte {
				return []byte(strings.Replace(baseRaw, "safe instruction", `\udc00`, 1))
			},
			want: "low surrogate",
		},
		{
			name: "duplicate top-level field",
			raw: func() []byte {
				return []byte(strings.Replace(baseRaw, `"version":"v1"`, `"version":"v1","version":"v1"`, 1))
			},
			want: "duplicate JSON object key",
		},
		{
			name: "duplicate nested field",
			raw: func() []byte {
				return []byte(strings.Replace(baseRaw, `"provider":"claude"`, `"provider":"claude","provider":"claude"`, 1))
			},
			want: "duplicate JSON object key",
		},
		{
			name: "unknown credential field",
			raw: func() []byte {
				return []byte(strings.Replace(baseRaw, `"version":"claude 1"`, `"version":"claude 1","credentials":{"token":"secret"}`, 1))
			},
			want: "exactly the documented fields",
		},
		{
			name: "missing instruction content",
			raw: func() []byte {
				return []byte(strings.Replace(baseRaw, `"instruction":{"content":"safe instruction","sha256":`, `"instruction":{"sha256":`, 1))
			},
			want: "exactly the documented fields",
		},
		{
			name: "non-empty MCP placeholder",
			raw: func() []byte {
				profile := base
				profile.MCPServers = []MCPServer{{}}
				profile.Revision = mustRevision(t, profile)
				return encodeProfileForTest(t, profile)
			},
			want: "MCP servers are unsupported",
		},
		{
			name: "raw MCP connection and credentials",
			raw: func() []byte {
				return []byte(strings.Replace(baseRaw, `"mcpServers":[]`, `"mcpServers":[{"url":"https://mcp.example","headers":{"Authorization":"secret"}}]`, 1))
			},
			want: "unknown field",
		},
		{
			name: "revision mismatch",
			raw: func() []byte {
				profile := base
				profile.Revision = "sha256:" + strings.Repeat("0", 64)
				return encodeProfileForTest(t, profile)
			},
			want: "revision does not match",
		},
		{
			name: "instruction digest mismatch",
			raw: func() []byte {
				profile := base
				profile.Instruction.SHA256 = ComputeDigest([]byte("other"))
				profile.Revision = mustRevision(t, profile)
				return encodeProfileForTest(t, profile)
			},
			want: "instruction digest does not match",
		},
		{
			name: "skill traversal",
			raw: func() []byte {
				profile := base
				profile.Skills[0].Files[1].Path = "../secret"
				profile.Revision = mustRevision(t, profile)
				return encodeProfileForTest(t, profile)
			},
			want: "normalized and relative",
		},
		{
			name: "skill path outside allowlist",
			raw: func() []byte {
				profile := base
				profile.Skills[0].Files[1].Path = "credentials.json"
				profile.Revision = mustRevision(t, profile)
				return encodeProfileForTest(t, profile)
			},
			want: "outside the allowlisted roots",
		},
		{
			name: "non-portable skill path",
			raw: func() []byte {
				profile := base
				profile.Skills[0].Files[1].Path = "references/résumé.md"
				profile.Revision = mustRevision(t, profile)
				return encodeProfileForTest(t, profile)
			},
			want: "portable ASCII names",
		},
		{
			name: "skill file case collision",
			raw: func() []byte {
				profile := base
				profile.Skills[0].Files = []SkillFile{
					skillFile("SKILL.md", "entry"),
					skillFile("assets/Tool.txt", "one"),
					skillFile("assets/tool.txt", "two"),
				}
				profile.Revision = mustRevision(t, profile)
				return encodeProfileForTest(t, profile)
			},
			want: "case-colliding path",
		},
		{
			name: "unsorted providers",
			raw: func() []byte {
				profile := base
				profile.Executables[0], profile.Executables[1] = profile.Executables[1], profile.Executables[0]
				profile.Revision = mustRevision(t, profile)
				return encodeProfileForTest(t, profile)
			},
			want: "providers must be sorted",
		},
		{
			name: "non-normalized executable path",
			raw: func() []byte {
				profile := base
				profile.Executables[0].Path = "/opt/local/../local/bin/claude"
				profile.Revision = mustRevision(t, profile)
				return encodeProfileForTest(t, profile)
			},
			want: "absolute and normalized",
		},
		{
			name: "missing arrays are not empty arrays",
			raw: func() []byte {
				return []byte(strings.Replace(baseRaw, `"skills":[`, `"skills":null,"unused":[`, 1))
			},
			want: "exactly the documented fields",
		},
		{
			name: "oversized instruction",
			raw: func() []byte {
				profile := base
				profile.Instruction = artifact(strings.Repeat("x", maxInstructionSize+1))
				profile.Revision = mustRevision(t, profile)
				return encodeProfileForTest(t, profile)
			},
			want: "instruction exceeds",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeProfile(test.raw())
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("DecodeProfile() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestDecodeProfileAcceptsValidEscapedSurrogatePair(t *testing.T) {
	profile := decodeTestProfile(t)
	profile.Instruction = artifact("safe 😀 instruction")
	profile.Revision = mustRevision(t, profile)
	raw := string(encodeProfileForTest(t, profile))
	raw = strings.Replace(raw, "😀", `\ud83d\ude00`, 1)
	decoded, err := DecodeProfile([]byte(raw))
	if err != nil {
		t.Fatalf("DecodeProfile(valid surrogate pair) error = %v", err)
	}
	if decoded.Instruction.Content != profile.Instruction.Content {
		t.Fatalf("decoded instruction = %q, want %q", decoded.Instruction.Content, profile.Instruction.Content)
	}
}

func TestDecodeProfileRejectsOversizedDocumentBeforeParsing(t *testing.T) {
	raw := []byte(strings.Repeat(" ", maxProfileBytes+1))
	if _, err := DecodeProfile(raw); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("DecodeProfile() error = %v, want size rejection", err)
	}
}

func decodeTestProfile(t *testing.T) Profile {
	t.Helper()
	profile := Profile{
		Version:   ProfileVersionV1,
		ProfileID: "decode-test",
		Executables: []Executable{
			{Provider: ProviderClaude, Path: "/opt/local/bin/claude", SHA256: "sha256:" + strings.Repeat("1", 64), Version: "claude 1"},
			{Provider: ProviderCodex, Path: "/opt/local/bin/codex", SHA256: "sha256:" + strings.Repeat("2", 64), Version: "codex 1"},
		},
		Instruction: artifact("safe instruction"),
		Skills: []Skill{{
			Name: "safe-skill",
			Files: []SkillFile{
				skillFile("SKILL.md", "entry"),
				skillFile("references/readme.md", "reference"),
			},
		}},
		MCPServers: []MCPServer{},
	}
	profile.Revision = mustRevision(t, profile)
	return profile
}

func encodeProfileForTest(t *testing.T, profile Profile) []byte {
	t.Helper()
	raw, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
