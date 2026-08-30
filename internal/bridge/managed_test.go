package bridge

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	a2agrpc "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedtransport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type managedRecordingAdapter struct {
	mu       sync.Mutex
	prompts  []string
	options  []executionOptions
	previous []string
}

func (adapter *managedRecordingAdapter) Run(_ context.Context, previous, prompt string, options executionOptions) (string, string, error) {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	adapter.previous = append(adapter.previous, previous)
	adapter.prompts = append(adapter.prompts, prompt)
	adapter.options = append(adapter.options, options)
	return "managed-ok", "11111111-1111-4111-8111-111111111111", nil
}

func (adapter *managedRecordingAdapter) recorded() ([]string, []executionOptions) {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return append([]string(nil), adapter.prompts...), append([]executionOptions(nil), adapter.options...)
}

func TestManagedRuntimeServesReadinessAndFixedA2AGRPC(t *testing.T) {
	workspace := t.TempDir()
	state := filepath.Join(t.TempDir(), "sessions.json")
	configured, err := DecodeManagedRuntimeConfig(
		[]byte(`{"version":"v2","runtime":"codex","root":{"templateName":"agent-one","instruction":"Stay in scope.","model":{"provider":"OpenAI","name":"gpt-5","reasoningEffort":"max","serviceTier":"fast"}}}`),
		managedAgentCardJSON(t), workspace, state,
	)
	if err != nil {
		t.Fatal(err)
	}
	configured.ReadinessToken = strings.Repeat("a", 64)
	configured.Activation = "sha256:" + strings.Repeat("b", 64)
	adapter := &managedRecordingAdapter{}
	catalog := executionCatalog{Profiles: []modelProfile{{Model: "gpt-5", Efforts: []string{"max"}, Speeds: []string{"standard", "fast"}}}}
	runtime, err := newManagedRuntimeServer(configured, adapter, catalog)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Stop)

	rawListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := managedtransport.WrapListener(rawListener, configured.ReadinessToken)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := &http.Server{Handler: runtime.Handler(), ReadHeaderTimeout: time.Second}
	go func() { _ = httpServer.Serve(listener) }()
	t.Cleanup(func() { _ = httpServer.Close() })

	authenticatedDial := func(ctx context.Context, _, address string) (net.Conn, error) {
		connection, dialErr := (&net.Dialer{}).DialContext(ctx, "tcp", address)
		if dialErr != nil {
			return nil, dialErr
		}
		if authErr := managedtransport.WritePreamble(ctx, connection, configured.ReadinessToken); authErr != nil {
			_ = connection.Close()
			return nil, authErr
		}
		return connection, nil
	}
	httpClient := &http.Client{Transport: &http.Transport{DialContext: authenticatedDial}}
	response, err := httpClient.Get("http://" + rawListener.Addr().String() + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /readyz status = %d", response.StatusCode)
	}
	if got := response.Header.Get(managedReadinessHeader); got != configured.ReadinessToken {
		t.Fatalf("GET /readyz readiness token = %q", got)
	}

	client, err := a2aclient.NewFromEndpoints(t.Context(), []*a2atype.AgentInterface{{
		URL: "passthrough:///managed-runtime", ProtocolBinding: a2atype.TransportProtocolGRPC, ProtocolVersion: a2atype.Version,
	}}, a2agrpc.WithGRPCTransport(
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return authenticatedDial(ctx, "tcp", rawListener.Addr().String())
		}),
	))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Destroy() })
	message := a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("inspect this"))
	message.ContextID = "22222222-2222-4222-8222-222222222222"
	result, err := client.SendMessage(t.Context(), &a2atype.SendMessageRequest{Message: message})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("managed A2A gRPC returned no result")
	}
	prompts, options := adapter.recorded()
	if len(prompts) != 1 || prompts[0] != "inspect this" {
		t.Fatalf("managed user prompts = %#v", prompts)
	}
	if len(options) != 1 || options[0] != (executionOptions{Model: "gpt-5", Effort: "max", Speed: "fast"}) {
		t.Fatalf("managed execution options = %#v", options)
	}

	continued := a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("continue with fixed profile"))
	continued.ContextID = message.ContextID
	if _, err := client.SendMessage(t.Context(), &a2atype.SendMessageRequest{
		Message: continued,
	}); err != nil {
		t.Fatal(err)
	}
	prompts, options = adapter.recorded()
	if len(prompts) != 2 || prompts[1] != "continue with fixed profile" || options[1] != (executionOptions{Model: "gpt-5", Effort: "max", Speed: "fast"}) {
		t.Fatalf("managed per-turn execution = prompts %#v, options %#v", prompts, options)
	}

	override := a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("override managed profile"))
	override.ContextID = message.ContextID
	if _, err := client.SendMessage(t.Context(), &a2atype.SendMessageRequest{
		Message:  override,
		Metadata: map[string]any{executionProfileExtensionURI: map[string]any{"speed": "standard"}},
	}); err != nil {
		t.Fatal(err)
	}
	if prompts, _ = adapter.recorded(); len(prompts) != 2 {
		t.Fatalf("managed speed override reached provider: %#v", prompts)
	}
}

func TestManagedRuntimeTransportRejectsUnauthenticatedHTTPAndGRPC(t *testing.T) {
	configured := ManagedRuntimeConfig{
		Runtime: "codex", Model: "gpt-5", Speed: "standard",
		Workspace: t.TempDir(), StateFile: filepath.Join(t.TempDir(), "sessions.json"),
		ReadinessToken: strings.Repeat("a", 64), Activation: "sha256:" + strings.Repeat("b", 64),
	}
	adapter := &managedRecordingAdapter{}
	catalog := executionCatalog{Profiles: []modelProfile{{Model: "gpt-5", Speeds: []string{"standard"}}}}
	runtime, err := newManagedRuntimeServer(configured, adapter, catalog)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Stop)
	rawListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := managedtransport.WrapListener(rawListener, configured.ReadinessToken)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: runtime.Handler(), ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	httpClient := &http.Client{Timeout: 3 * time.Second}
	if response, requestErr := httpClient.Get("http://" + rawListener.Addr().String() + "/readyz"); requestErr == nil {
		_ = response.Body.Close()
		t.Fatalf("unauthenticated readiness status = %d", response.StatusCode)
	}
	grpcClient, err := a2aclient.NewFromEndpoints(t.Context(), []*a2atype.AgentInterface{{
		URL: "passthrough:///managed-runtime", ProtocolBinding: a2atype.TransportProtocolGRPC, ProtocolVersion: a2atype.Version,
	}}, a2agrpc.WithGRPCTransport(
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", rawListener.Addr().String())
		}),
	))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = grpcClient.Destroy() })
	requestCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	message := a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("must not execute"))
	message.ContextID = "33333333-3333-4333-8333-333333333333"
	if _, sendErr := grpcClient.SendMessage(requestCtx, &a2atype.SendMessageRequest{Message: message}); sendErr == nil {
		t.Fatal("unauthenticated managed gRPC request succeeded")
	}
	if prompts, _ := adapter.recorded(); len(prompts) != 0 {
		t.Fatalf("unauthenticated request reached provider: %#v", prompts)
	}
}

func TestManagedRuntimeActivationNamespacesReplayAndProviderSession(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "sessions.json")
	catalog := executionCatalog{Profiles: []modelProfile{{Model: "gpt-5", Speeds: []string{"standard"}}}}
	invoke := func(configured ManagedRuntimeConfig, adapter *managedRecordingAdapter) {
		t.Helper()
		runtime, err := newManagedRuntimeServer(configured, adapter, catalog)
		if err != nil {
			t.Fatal(err)
		}
		rawListener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listener, err := managedtransport.WrapListener(rawListener, configured.ReadinessToken)
		if err != nil {
			t.Fatal(err)
		}
		server := &http.Server{Handler: runtime.Handler(), ReadHeaderTimeout: time.Second}
		go func() { _ = server.Serve(listener) }()
		client, err := a2aclient.NewFromEndpoints(t.Context(), []*a2atype.AgentInterface{{
			URL: "passthrough:///managed-runtime", ProtocolBinding: a2atype.TransportProtocolGRPC, ProtocolVersion: a2atype.Version,
		}}, a2agrpc.WithGRPCTransport(
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				connection, dialErr := (&net.Dialer{}).DialContext(ctx, "tcp", rawListener.Addr().String())
				if dialErr != nil {
					return nil, dialErr
				}
				if authErr := managedtransport.WritePreamble(ctx, connection, configured.ReadinessToken); authErr != nil {
					_ = connection.Close()
					return nil, authErr
				}
				return connection, nil
			}),
		))
		if err != nil {
			t.Fatal(err)
		}
		message := a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("same request"))
		message.ID = "44444444-4444-4444-8444-444444444444"
		message.ContextID = "55555555-5555-4555-8555-555555555555"
		if _, err := client.SendMessage(t.Context(), &a2atype.SendMessageRequest{Message: message}); err != nil {
			t.Fatal(err)
		}
		_ = client.Destroy()
		_ = server.Close()
		runtime.Stop()
	}

	base := ManagedRuntimeConfig{
		Runtime: "codex", Model: "gpt-5", Speed: "standard", Workspace: t.TempDir(), StateFile: stateFile,
		ReadinessToken: strings.Repeat("a", 64),
	}
	first := &managedRecordingAdapter{}
	firstConfig := base
	firstConfig.Activation = "sha256:" + strings.Repeat("b", 64)
	invoke(firstConfig, first)
	second := &managedRecordingAdapter{}
	secondConfig := base
	secondConfig.Activation = "sha256:" + strings.Repeat("c", 64)
	invoke(secondConfig, second)
	if prompts, _ := first.recorded(); len(prompts) != 1 {
		t.Fatalf("first activation provider calls = %#v", prompts)
	}
	if prompts, _ := second.recorded(); len(prompts) != 1 {
		t.Fatalf("second activation reused first activation state: %#v", prompts)
	}
}

func TestManagedRuntimeRejectsMissingReadinessToken(t *testing.T) {
	configured := ManagedRuntimeConfig{
		Runtime: "codex", Model: "gpt-5", Workspace: t.TempDir(),
		StateFile:  filepath.Join(t.TempDir(), "sessions.json"),
		Activation: "sha256:" + strings.Repeat("b", 64),
	}
	adapter := &managedRecordingAdapter{}
	catalog := executionCatalog{Profiles: []modelProfile{{Model: "gpt-5", Speeds: []string{"standard"}}}}
	if _, err := newManagedRuntimeServer(configured, adapter, catalog); err == nil {
		t.Fatal("newManagedRuntimeServer() accepted a missing readiness token")
	}
	configured.ReadinessToken = strings.Repeat("A", 64)
	if _, err := newManagedRuntimeServer(configured, adapter, catalog); err == nil {
		t.Fatal("newManagedRuntimeServer() accepted a non-canonical readiness token")
	}
}

func TestDecodeManagedRuntimeConfigFailsClosed(t *testing.T) {
	workspace := t.TempDir()
	state := filepath.Join(t.TempDir(), "sessions.json")
	card := managedAgentCardJSON(t)
	valid := `{"version":"v2","runtime":"codex","root":{"templateName":"agent-one","model":{"provider":"OpenAI","name":"gpt-5"}}}`
	tests := []struct {
		name string
		raw  string
	}{
		{name: "non canonical", raw: " " + valid},
		{name: "duplicate", raw: `{"version":"v2","version":"v2","runtime":"codex","root":{"templateName":"agent-one","model":{"provider":"OpenAI","name":"gpt-5"}}}`},
		{name: "skill before materializer", raw: `{"version":"v2","runtime":"codex","root":{"templateName":"agent-one","model":{"provider":"OpenAI","name":"gpt-5"},"skills":[{"name":"review"}]}}`},
		{name: "provider mismatch", raw: `{"version":"v2","runtime":"codex","root":{"templateName":"agent-one","model":{"provider":"Anthropic","name":"gpt-5"}}}`},
		{name: "unknown Codex service tier", raw: `{"version":"v2","runtime":"codex","root":{"templateName":"agent-one","model":{"provider":"OpenAI","name":"gpt-5","serviceTier":"priority"}}}`},
		{name: "Claude service tier", raw: `{"version":"v2","runtime":"claude","root":{"templateName":"agent-one","model":{"provider":"Anthropic","name":"claude-sonnet","serviceTier":"fast"}}}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := DecodeManagedRuntimeConfig([]byte(test.raw), card, workspace, state); err == nil {
				t.Fatal("DecodeManagedRuntimeConfig() accepted unsafe input")
			}
		})
	}
	if _, err := DecodeManagedRuntimeConfig([]byte(valid), card, workspace, "relative.json"); err == nil {
		t.Fatal("DecodeManagedRuntimeConfig() accepted a relative state path")
	}
}

func TestDecodeManagedRuntimeConfigMapsCodexFastAndFrontierEffort(t *testing.T) {
	raw := []byte(`{"version":"v2","runtime":"codex","root":{"templateName":"agent-one","model":{"provider":"OpenAI","name":"gpt-5.6-codex","reasoningEffort":"ultra","serviceTier":"fast"}}}`)
	configured, err := DecodeManagedRuntimeConfig(raw, managedAgentCardJSON(t), t.TempDir(), filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if configured.Model != "gpt-5.6-codex" || configured.Effort != "ultra" || configured.Speed != "fast" {
		t.Fatalf("managed Codex execution profile = model %q effort %q speed %q", configured.Model, configured.Effort, configured.Speed)
	}
}

func managedAgentCardJSON(t *testing.T) []byte {
	t.Helper()
	raw, err := json.Marshal(&a2atype.AgentCard{
		Name: "agent_one", Version: "v2",
		SupportedInterfaces: []*a2atype.AgentInterface{a2atype.NewAgentInterface("http://127.0.0.1:80", a2atype.TransportProtocolGRPC)},
		DefaultInputModes:   []string{"text"}, DefaultOutputModes: []string{"text"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "\n") {
		t.Fatal("test Agent Card is not compact")
	}
	return raw
}
