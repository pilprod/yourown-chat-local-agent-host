package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2asrv"
	a2av1 "github.com/a2aproject/a2a-go/v2/a2a"
	a2aclientv1 "github.com/a2aproject/a2a-go/v2/a2aclient"
)

func testExternalProfile(revision, instruction string) externalAgentProfile {
	return externalAgentProfile{
		Version:     "v1",
		Revision:    revision,
		Instruction: instruction,
		Tools:       []externalAgentTool{},
	}
}

func externalProfileMetadataValue(t *testing.T, profile externalAgentProfile) map[string]any {
	t.Helper()
	raw, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func trustedDispatchContext() context.Context {
	return context.WithValue(context.Background(), internalDispatchContextKey{}, true)
}

func TestParseExternalAgentProfileRequiresTrustedRequestMetadata(t *testing.T) {
	profile := testExternalProfile(strings.Repeat("a", 64), "review carefully")
	request := &a2asrv.RequestContext{
		Message:  &a2a.Message{},
		Metadata: map[string]any{externalAgentProfileExtensionURI: externalProfileMetadataValue(t, profile)},
	}
	parsed, present, err := parseExternalAgentProfile(trustedDispatchContext(), request)
	if err != nil || !present || parsed.pin() != profile.pin() {
		t.Fatalf("parseExternalAgentProfile() profile=%#v present=%v err=%v", parsed, present, err)
	}
	if _, _, err := parseExternalAgentProfile(context.Background(), request); err == nil || !strings.Contains(err.Error(), "trusted connector") {
		t.Fatalf("untrusted profile error = %v", err)
	}

	request.Message.Metadata = map[string]any{externalAgentProfileExtensionURI: externalProfileMetadataValue(t, profile)}
	if _, _, err := parseExternalAgentProfile(trustedDispatchContext(), request); err == nil || !strings.Contains(err.Error(), "message metadata") {
		t.Fatalf("message metadata error = %v", err)
	}
}

func TestParseExternalAgentProfileRejectsMalformedAndUnsupportedValues(t *testing.T) {
	valid := externalProfileMetadataValue(t, testExternalProfile(strings.Repeat("b", 64), "policy"))
	tests := map[string]func(map[string]any){
		"missing field":    func(value map[string]any) { delete(value, "instruction") },
		"unknown field":    func(value map[string]any) { value["model"] = "cluster-model" },
		"wrong version":    func(value map[string]any) { value["version"] = "v2" },
		"invalid revision": func(value map[string]any) { value["revision"] = "sha256:not-a-digest" },
		"wrong tools type": func(value map[string]any) { value["tools"] = nil },
		"nonempty tools": func(value map[string]any) {
			value["tools"] = []any{map[string]any{"server": "local-mcp", "allow": []any{"read"}}}
		},
		"duplicate tool servers": func(value map[string]any) {
			value["tools"] = []any{
				map[string]any{"server": "local-mcp", "allow": []any{"read"}},
				map[string]any{"server": "local-mcp", "allow": []any{"write"}},
			}
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			value := make(map[string]any, len(valid)+1)
			for key, item := range valid {
				value[key] = item
			}
			mutate(value)
			request := &a2asrv.RequestContext{Message: &a2a.Message{}, Metadata: map[string]any{externalAgentProfileExtensionURI: value}}
			if _, _, err := parseExternalAgentProfile(trustedDispatchContext(), request); err == nil {
				t.Fatal("expected invalid external profile to be rejected")
			}
		})
	}
}

func TestRejectDuplicateJSONFieldsBeforeA2ADecode(t *testing.T) {
	called := false
	handler := rejectDuplicateJSONFields(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		called = true
	}))
	body := `{"jsonrpc":"2.0","params":{"metadata":{"` + externalAgentProfileExtensionURI + `":{"version":"v1","revision":"` + strings.Repeat("a", 64) + `","instruction":"first","instruction":"second","tools":[]}}}}`
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/codex/v1/invoke", bytes.NewBufferString(body)))
	if response.Code != http.StatusBadRequest || called {
		t.Fatalf("duplicate JSON status=%d called=%v", response.Code, called)
	}
}

func TestResolveExternalAgentProfilePinsRevisionAndContents(t *testing.T) {
	first := testExternalProfile(strings.Repeat("a", 64), "first")
	instruction, pin, shouldPin, err := resolveExternalAgentProfile("", externalProfilePin{}, false, first, true)
	if err != nil || !shouldPin || !instruction.Present || instruction.Text != "first" || pin != first.pin() {
		t.Fatalf("new profile instruction=%#v pin=%#v shouldPin=%v err=%v", instruction, pin, shouldPin, err)
	}
	if _, _, _, err := resolveExternalAgentProfile("cli-session", pin, true, first, false); err == nil {
		t.Fatal("pinned external session accepted a request without its profile")
	}
	changedRevision := testExternalProfile(strings.Repeat("b", 64), "first")
	if _, _, _, err := resolveExternalAgentProfile("cli-session", pin, true, changedRevision, true); err == nil {
		t.Fatal("pinned external session accepted a revision change")
	}
	changedInstruction := testExternalProfile(first.Revision, "changed")
	if _, _, _, err := resolveExternalAgentProfile("cli-session", pin, true, changedInstruction, true); err == nil {
		t.Fatal("pinned external session accepted changed contents under the same revision")
	}
	if _, _, _, err := resolveExternalAgentProfile("legacy-session", externalProfilePin{}, false, first, true); err == nil || !strings.Contains(err.Error(), "predates") {
		t.Fatalf("legacy external profile error = %v", err)
	}
}

func TestRequestDigestIncludesCanonicalExternalProfile(t *testing.T) {
	first := testExternalProfile(strings.Repeat("a", 64), "first")
	second := testExternalProfile(strings.Repeat("a", 64), "second")
	firstDigest := requestDigest("prompt", executionOptions{}, false, first, true)
	secondDigest := requestDigest("prompt", executionOptions{}, false, second, true)
	if firstDigest == secondDigest || firstDigest == promptDigest("prompt") {
		t.Fatal("external profile was not included in the invocation digest")
	}
}

func TestExternalProfileExecutesOnlyThroughInternalHandlerAndPinsSession(t *testing.T) {
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	adapter := &fakeAdapter{}
	server := newServerWithAdapters(
		Config{PublicBaseURL: "http://bridge.test", TurnTimeout: time.Minute},
		store,
		map[string]AgentAdapter{"codex": adapter},
	)
	profile := testExternalProfile(strings.Repeat("a", 64), "cluster instruction")
	contextID := "external-context"

	send := func(t *testing.T, handler http.Handler, contextID string, profile *externalAgentProfile, options map[string]any) *a2a.Task {
		t.Helper()
		message := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "user prompt"})
		message.ContextID = contextID
		metadata := map[string]any{}
		if profile != nil {
			metadata[externalAgentProfileExtensionURI] = externalProfileMetadataValue(t, *profile)
		}
		if options != nil {
			metadata[executionProfileExtensionURI] = options
		}
		result, err := newTestClient(t, handler, false).SendMessage(t.Context(), &a2a.MessageSendParams{Message: message, Metadata: metadata})
		if err != nil {
			t.Fatal(err)
		}
		task, ok := result.(*a2a.Task)
		if !ok {
			t.Fatalf("result = %#v", result)
		}
		return task
	}

	task := send(t, server.InternalHandler(), contextID, &profile, nil)
	if task.Status.State != a2a.TaskStateCompleted || adapter.callCount() != 1 {
		t.Fatalf("internal task state=%s calls=%d", task.Status.State, adapter.callCount())
	}
	if got := adapter.instructions[0]; !got.Present || got.Text != profile.Instruction {
		t.Fatalf("adapter instruction = %#v", got)
	}

	changed := testExternalProfile(strings.Repeat("b", 64), profile.Instruction)
	if task := send(t, server.InternalHandler(), contextID, &changed, nil); task.Status.State != a2a.TaskStateFailed || adapter.callCount() != 1 {
		t.Fatalf("revision change state=%s calls=%d", task.Status.State, adapter.callCount())
	}
	if task := send(t, server.InternalHandler(), contextID, nil, nil); task.Status.State != a2a.TaskStateFailed || adapter.callCount() != 1 {
		t.Fatalf("missing pinned profile state=%s calls=%d", task.Status.State, adapter.callCount())
	}
	if task := send(t, server.Handler(), "network-context", &profile, nil); task.Status.State != a2a.TaskStateFailed || adapter.callCount() != 1 {
		t.Fatalf("network spoof state=%s calls=%d", task.Status.State, adapter.callCount())
	}

	tools := profile
	tools.Tools = []externalAgentTool{{Server: "local-mcp", Allow: []string{"read"}}}
	if task := send(t, server.InternalHandler(), "tools-context", &tools, nil); task.Status.State != a2a.TaskStateFailed || adapter.callCount() != 1 {
		t.Fatalf("unsupported tools state=%s calls=%d", task.Status.State, adapter.callCount())
	}

	execution := map[string]any{"model": "gpt-test", "effort": "high", "speed": "fast"}
	if task := send(t, server.InternalHandler(), "combined-context", &profile, execution); task.Status.State != a2a.TaskStateCompleted || adapter.callCount() != 2 {
		t.Fatalf("combined profile state=%s calls=%d", task.Status.State, adapter.callCount())
	}
	if got := adapter.options[1]; got != (executionOptions{Model: "gpt-test", Effort: "high", Speed: "fast"}) {
		t.Fatalf("local execution profile selection = %#v", got)
	}
}

func TestExternalProfileCapabilityIsPrivateAndExact(t *testing.T) {
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := newServerWithAdapters(
		Config{PublicBaseURL: "http://bridge.test", TurnTimeout: time.Minute},
		store,
		map[string]AgentAdapter{"codex": &fakeAdapter{}},
	)
	wantParams := map[string]any{"version": "v1", "instruction": true, "tools": false}

	for _, test := range []struct {
		name    string
		path    string
		v1      bool
		handler http.Handler
		want    bool
	}{
		{name: "public legacy", path: "/codex/.well-known/agent-card.json", handler: server.Handler()},
		{name: "internal legacy", path: "/codex/.well-known/agent-card.json", handler: server.InternalHandler(), want: true},
		{name: "public v1", path: "/codex/v1/.well-known/agent-card.json", v1: true, handler: server.Handler()},
		{name: "internal v1", path: "/codex/v1/.well-known/agent-card.json", v1: true, handler: server.InternalHandler(), want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			test.handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("Agent Card status = %d", response.Code)
			}
			var extensions []struct {
				URI    string         `json:"uri"`
				Params map[string]any `json:"params"`
			}
			if test.v1 {
				var card a2av1.AgentCard
				if err := json.Unmarshal(response.Body.Bytes(), &card); err != nil {
					t.Fatal(err)
				}
				for _, extension := range card.Capabilities.Extensions {
					extensions = append(extensions, struct {
						URI    string         `json:"uri"`
						Params map[string]any `json:"params"`
					}{URI: extension.URI, Params: extension.Params})
				}
			} else {
				var card a2a.AgentCard
				if err := json.Unmarshal(response.Body.Bytes(), &card); err != nil {
					t.Fatal(err)
				}
				for _, extension := range card.Capabilities.Extensions {
					extensions = append(extensions, struct {
						URI    string         `json:"uri"`
						Params map[string]any `json:"params"`
					}{URI: extension.URI, Params: extension.Params})
				}
			}
			count := 0
			for _, extension := range extensions {
				if extension.URI == externalAgentProfileExtensionURI {
					count++
					if !reflect.DeepEqual(extension.Params, wantParams) {
						t.Fatalf("external profile params = %#v", extension.Params)
					}
				}
			}
			wantCount := 0
			if test.want {
				wantCount = 1
			}
			if count != wantCount {
				t.Fatalf("external profile extension count = %d, want %d; extensions=%#v", count, wantCount, extensions)
			}
		})
	}
}

func TestA2AV1InternalConnectorAppliesExternalInstruction(t *testing.T) {
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	adapter := &fakeAdapter{}
	server := newServerWithAdapters(
		Config{PublicBaseURL: "http://bridge.test", TurnTimeout: time.Minute},
		store,
		map[string]AgentAdapter{"codex": adapter},
	)
	client, err := a2aclientv1.NewFromEndpoints(t.Context(), []*a2av1.AgentInterface{
		a2av1.NewAgentInterface("http://bridge.test/codex/v1/invoke", a2av1.TransportProtocolJSONRPC),
	}, a2aclientv1.WithJSONRPCTransport(newHandlerHTTPClient(server.InternalHandler())))
	if err != nil {
		t.Fatal(err)
	}
	profile := testExternalProfile(strings.Repeat("c", 64), "private connector instruction")
	message := a2av1.NewMessage(a2av1.MessageRoleUser, a2av1.NewTextPart("user prompt"))
	message.ID = "v1-external-message"
	message.ContextID = "v1-external-context"
	result, err := client.SendMessage(t.Context(), &a2av1.SendMessageRequest{
		Message:  message,
		Metadata: map[string]any{externalAgentProfileExtensionURI: externalProfileMetadataValue(t, profile)},
	})
	if err != nil {
		t.Fatal(err)
	}
	task, ok := result.(*a2av1.Task)
	if !ok || task.Status.State != a2av1.TaskStateCompleted || adapter.callCount() != 1 {
		t.Fatalf("v1 external result=%#v calls=%d", result, adapter.callCount())
	}
	if got := adapter.instructions[0]; !got.Present || got.Text != profile.Instruction {
		t.Fatalf("v1 adapter instruction = %#v", got)
	}
}
