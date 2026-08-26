package bridge

import (
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2asrv"
)

func TestParseExecutionOptionsUsesRequestMetadata(t *testing.T) {
	message := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "prompt"})
	request := &a2asrv.RequestContext{
		Message: message,
		Metadata: map[string]any{
			executionProfileExtensionURI: map[string]any{
				"model":  "gpt-test",
				"effort": " HIGH ",
				"speed":  " FAST ",
			},
		},
	}
	options, present, err := parseExecutionOptions(request)
	if err != nil {
		t.Fatal(err)
	}
	want := executionOptions{Model: "gpt-test", Effort: "high", Speed: "fast"}
	if !present || options != want {
		t.Fatalf("parseExecutionOptions() options=%#v present=%v, want %#v", options, present, want)
	}
}

func TestParseExecutionOptionsRejectsUnsafeShapes(t *testing.T) {
	for name, request := range map[string]*a2asrv.RequestContext{
		"message metadata": {
			Message: &a2a.Message{Metadata: executionProfileMetadata(executionOptions{Model: "gpt-test"})},
		},
		"unknown field": {
			Message: &a2a.Message{},
			Metadata: map[string]any{executionProfileExtensionURI: map[string]any{
				"model": "gpt-test",
				"extra": true,
			}},
		},
		"invalid model": {
			Message: &a2a.Message{},
			Metadata: map[string]any{executionProfileExtensionURI: map[string]any{
				"model": "gpt test; rm",
			}},
		},
		"invalid speed": {
			Message: &a2a.Message{},
			Metadata: map[string]any{executionProfileExtensionURI: map[string]any{
				"model": "gpt-test",
				"speed": "turbo",
			}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := parseExecutionOptions(request); err == nil {
				t.Fatal("expected invalid execution profile to be rejected")
			}
		})
	}
}

func TestExecutionCatalogValidation(t *testing.T) {
	catalog := executionCatalog{Profiles: []modelProfile{{
		Model:   "gpt-test",
		Efforts: []string{"low", "high"},
		Speeds:  []string{"standard", "fast"},
	}}}
	if err := catalog.validate(executionOptions{Model: "gpt-test", Effort: "high", Speed: "fast"}); err != nil {
		t.Fatalf("valid profile rejected: %v", err)
	}
	for name, options := range map[string]executionOptions{
		"unknown model":  {Model: "other"},
		"unknown effort": {Model: "gpt-test", Effort: "ultra"},
		"unknown speed":  {Model: "gpt-test", Speed: "turbo"},
		"missing model":  {Effort: "high"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := catalog.validate(options); err == nil {
				t.Fatal("expected catalog validation error")
			}
		})
	}
}

func TestResolveExecutionOptionsProtectsLegacyAndPinnedContexts(t *testing.T) {
	if _, _, err := resolveExecutionOptions("legacy-session", sessionProfile{}, false, executionOptions{Model: "gpt-test"}, true); err == nil || !strings.Contains(err.Error(), "predates") {
		t.Fatalf("legacy context error = %v", err)
	}
	pinned := sessionProfile{Model: "gpt-test", Effort: "high"}
	effective, pin, err := resolveExecutionOptions("session", pinned, true, executionOptions{Speed: "fast"}, true)
	if err != nil || pin || effective != (executionOptions{Model: "gpt-test", Effort: "high", Speed: "fast"}) {
		t.Fatalf("pinned context effective=%#v pin=%v err=%v", effective, pin, err)
	}
	if _, _, err := resolveExecutionOptions("session", pinned, true, executionOptions{Model: "other"}, true); err == nil {
		t.Fatal("expected pinned model change to fail")
	}
}

func TestRequestDigestPreservesLegacyAndIncludesProfile(t *testing.T) {
	if got := requestDigest("prompt", executionOptions{}, false, externalAgentProfile{}, false); got != promptDigest("prompt") {
		t.Fatalf("legacy digest changed: %q", got)
	}
	standard := requestDigest("prompt", executionOptions{Model: "gpt-test", Speed: "standard"}, true, externalAgentProfile{}, false)
	fast := requestDigest("prompt", executionOptions{Model: "gpt-test", Speed: "fast"}, true, externalAgentProfile{}, false)
	if standard == fast || standard == promptDigest("prompt") {
		t.Fatal("execution profile was not included in the request digest")
	}
}
