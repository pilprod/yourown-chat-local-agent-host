package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2aclient"
	"github.com/a2aproject/a2a-go/a2asrv"
	a2av1 "github.com/a2aproject/a2a-go/v2/a2a"
	a2aclientv1 "github.com/a2aproject/a2a-go/v2/a2aclient"
)

type fakeAdapter struct {
	mu           sync.Mutex
	previous     []string
	options      []executionOptions
	instructions []invocationInstruction
	calls        int
}

func (f *fakeAdapter) Run(_ context.Context, previousSessionID, prompt string, options executionOptions, instruction invocationInstruction) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.previous = append(f.previous, previousSessionID)
	f.options = append(f.options, options)
	f.instructions = append(f.instructions, instruction)
	return "answer: " + prompt, "cli-session", nil
}

func (f *fakeAdapter) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeAdapter) ExecutionCatalog() executionCatalog {
	return executionCatalog{Profiles: []modelProfile{{
		Model:   "gpt-test",
		Efforts: []string{"low", "high"},
		Speeds:  []string{"standard", "fast"},
	}}}
}

type blockingAdapter struct {
	started  chan struct{}
	canceled chan struct{}
	once     sync.Once
}

type responseAdapter struct {
	response string
}

func (a responseAdapter) Run(_ context.Context, _, _ string, _ executionOptions, _ invocationInstruction) (string, string, error) {
	return a.response, "cli-session", nil
}

type gateAdapter struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (a *gateAdapter) Run(ctx context.Context, _, _ string, _ executionOptions, _ invocationInstruction) (string, string, error) {
	a.mu.Lock()
	a.calls++
	a.mu.Unlock()
	a.once.Do(func() { close(a.started) })
	select {
	case <-a.release:
		return "done", "cli-session", nil
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
}

func (a *gateAdapter) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

type recordingQueue struct {
	events []a2a.Event
}

func (q *recordingQueue) Read(context.Context) (a2a.Event, a2a.TaskVersion, error) {
	return nil, a2a.TaskVersionMissing, errors.New("recording queue is write-only")
}

func (q *recordingQueue) Write(_ context.Context, event a2a.Event) error {
	q.events = append(q.events, event)
	return nil
}

func (q *recordingQueue) WriteVersioned(_ context.Context, event a2a.Event, _ a2a.TaskVersion) error {
	q.events = append(q.events, event)
	return nil
}

func (q *recordingQueue) Close() error { return nil }

func (b *blockingAdapter) Run(ctx context.Context, _, _ string, _ executionOptions, _ invocationInstruction) (string, string, error) {
	b.once.Do(func() { close(b.started) })
	<-ctx.Done()
	close(b.canceled)
	return "", "", ctx.Err()
}

func TestA2ASessionContinuity(t *testing.T) {
	adapter := &fakeAdapter{}
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{PublicBaseURL: "http://bridge.test", TurnTimeout: time.Minute}
	server := newServerWithAdapters(cfg, store, map[string]AgentAdapter{"codex": adapter})
	client := newTestClient(t, server.Handler(), false)
	contextID := "shared-context"
	for _, prompt := range []string{"first", "second"} {
		message := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: prompt})
		message.ContextID = contextID
		result, err := client.SendMessage(t.Context(), &a2a.MessageSendParams{Message: message})
		if err != nil {
			t.Fatal(err)
		}
		task, ok := result.(*a2a.Task)
		if !ok || task.Status.State != a2a.TaskStateCompleted {
			t.Fatalf("unexpected result: %#v", result)
		}
	}
	if len(adapter.previous) != 2 || adapter.previous[0] != "" || adapter.previous[1] != "cli-session" {
		t.Fatalf("unexpected session history: %#v", adapter.previous)
	}
}

func TestInternalHandlerBypassesOnlyNetworkBearerAndRuntimeListIsImmutable(t *testing.T) {
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := newServerWithAdapters(
		Config{PublicBaseURL: "http://bridge.test", BearerToken: "network-only-secret", TurnTimeout: time.Minute},
		store,
		map[string]AgentAdapter{"codex": &fakeAdapter{}, "claude": &fakeAdapter{}},
	)

	request := httptest.NewRequest(http.MethodGet, "/codex/v1/.well-known/agent-card.json", nil)
	networkResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(networkResponse, request)
	if networkResponse.Code != http.StatusUnauthorized {
		t.Fatalf("network handler status = %d, want 401", networkResponse.Code)
	}

	internalResponse := httptest.NewRecorder()
	server.InternalHandler().ServeHTTP(internalResponse, request.Clone(request.Context()))
	if internalResponse.Code != http.StatusOK {
		t.Fatalf("internal handler status = %d, want 200", internalResponse.Code)
	}

	runtimes := server.AvailableRuntimes()
	if got := strings.Join(runtimes, ","); got != "claude,codex" {
		t.Fatalf("available runtimes = %q", got)
	}
	runtimes[0] = "mutated"
	if got := strings.Join(server.AvailableRuntimes(), ","); got != "claude,codex" {
		t.Fatalf("server runtimes changed through returned slice: %q", got)
	}
}

func TestA2AExecutionProfileIsPinnedAndReturned(t *testing.T) {
	adapter := &fakeAdapter{}
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := newServerWithAdapters(
		Config{PublicBaseURL: "http://bridge.test", InstanceID: "slot-1", TurnTimeout: time.Minute},
		store,
		map[string]AgentAdapter{"codex": adapter},
	)
	client := newTestClient(t, server.Handler(), false)
	contextID := "profile-context"

	first := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "first"})
	first.ID = "profile-message"
	first.ContextID = contextID
	firstParams := &a2a.MessageSendParams{
		Message:  first,
		Metadata: executionProfileMetadata(executionOptions{Model: "gpt-test", Effort: "high", Speed: "standard"}),
	}
	result, err := client.SendMessage(t.Context(), firstParams)
	if err != nil {
		t.Fatal(err)
	}
	task, ok := result.(*a2a.Task)
	if !ok || task.Status.State != a2a.TaskStateCompleted || len(task.Artifacts) != 1 {
		t.Fatalf("unexpected profiled result: %#v", result)
	}
	metadata, ok := task.Artifacts[0].Metadata[executionProfileExtensionURI].(map[string]any)
	if !ok || metadata["model"] != "gpt-test" || metadata["effort"] != "high" || metadata["speed"] != "standard" {
		t.Fatalf("effective execution profile = %#v", task.Artifacts[0].Metadata)
	}

	second := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "second"})
	second.ID = "profile-message-2"
	second.ContextID = contextID
	result, err = client.SendMessage(t.Context(), &a2a.MessageSendParams{
		Message:  second,
		Metadata: executionProfileMetadata(executionOptions{Speed: "fast"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if task, ok = result.(*a2a.Task); !ok || task.Status.State != a2a.TaskStateCompleted {
		t.Fatalf("unexpected second profiled result: %#v", result)
	}

	adapter.mu.Lock()
	gotOptions := append([]executionOptions(nil), adapter.options...)
	adapter.mu.Unlock()
	wantOptions := []executionOptions{
		{Model: "gpt-test", Effort: "high", Speed: "standard"},
		{Model: "gpt-test", Effort: "high", Speed: "fast"},
	}
	if len(gotOptions) != len(wantOptions) || gotOptions[0] != wantOptions[0] || gotOptions[1] != wantOptions[1] {
		t.Fatalf("adapter options = %#v, want %#v", gotOptions, wantOptions)
	}

	changedEffort := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "change effort"})
	changedEffort.ID = "profile-message-3"
	changedEffort.ContextID = contextID
	result, err = client.SendMessage(t.Context(), &a2a.MessageSendParams{
		Message:  changedEffort,
		Metadata: executionProfileMetadata(executionOptions{Effort: "low"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if task, ok = result.(*a2a.Task); !ok || task.Status.State != a2a.TaskStateFailed {
		t.Fatalf("effort change was not rejected: %#v", result)
	}
	if got := adapter.callCount(); got != 2 {
		t.Fatalf("adapter calls after rejected effort change = %d, want 2", got)
	}
}

func TestA2AIdempotencyIncludesExecutionProfile(t *testing.T) {
	adapter := &fakeAdapter{}
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := newServerWithAdapters(Config{PublicBaseURL: "http://bridge.test", TurnTimeout: time.Minute}, store, map[string]AgentAdapter{"codex": adapter})
	client := newTestClient(t, server.Handler(), false)
	message := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "same prompt"})
	message.ID = "same-message"
	message.ContextID = "same-context"

	for _, speed := range []string{"standard", "fast"} {
		result, err := client.SendMessage(t.Context(), &a2a.MessageSendParams{
			Message:  message,
			Metadata: executionProfileMetadata(executionOptions{Model: "gpt-test", Effort: "high", Speed: speed}),
		})
		if err != nil {
			t.Fatal(err)
		}
		task, ok := result.(*a2a.Task)
		if !ok {
			t.Fatalf("unexpected result: %#v", result)
		}
		if speed == "standard" && task.Status.State != a2a.TaskStateCompleted {
			t.Fatalf("initial request state = %s", task.Status.State)
		}
		if speed == "fast" && task.Status.State != a2a.TaskStateFailed {
			t.Fatalf("profile conflict state = %s", task.Status.State)
		}
	}
	if got := adapter.callCount(); got != 1 {
		t.Fatalf("adapter calls = %d, want 1", got)
	}
}

func executionProfileMetadata(options executionOptions) map[string]any {
	return map[string]any{executionProfileExtensionURI: options.metadata()}
}

func TestA2AV1Invocation(t *testing.T) {
	adapter := &fakeAdapter{}
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{PublicBaseURL: "http://bridge.test", TurnTimeout: time.Minute}
	server := newServerWithAdapters(cfg, store, map[string]AgentAdapter{"codex": adapter})
	client, err := a2aclientv1.NewFromEndpoints(t.Context(), []*a2av1.AgentInterface{
		a2av1.NewAgentInterface("http://bridge.test/codex/v1/invoke", a2av1.TransportProtocolJSONRPC),
	}, a2aclientv1.WithJSONRPCTransport(newHandlerHTTPClient(server.Handler())))
	if err != nil {
		t.Fatal(err)
	}

	message := a2av1.NewMessage(a2av1.MessageRoleUser, a2av1.NewTextPart("native v1"))
	message.ID = "v1-message"
	message.ContextID = "v1-context"
	result, err := client.SendMessage(t.Context(), &a2av1.SendMessageRequest{
		Message:  message,
		Metadata: executionProfileMetadata(executionOptions{Model: "gpt-test", Effort: "high", Speed: "fast"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	task, ok := result.(*a2av1.Task)
	if !ok || task.Status.State != a2av1.TaskStateCompleted {
		t.Fatalf("unexpected v1 result: %#v", result)
	}
	if len(task.Artifacts) != 1 || len(task.Artifacts[0].Parts) != 1 || task.Artifacts[0].Parts[0].Text() != "answer: native v1" {
		t.Fatalf("unexpected v1 artifacts: %#v", task.Artifacts)
	}
	profile, ok := task.Artifacts[0].Metadata[executionProfileExtensionURI].(map[string]any)
	if !ok || profile["model"] != "gpt-test" || profile["effort"] != "high" || profile["speed"] != "fast" {
		t.Fatalf("unexpected v1 execution profile: %#v", task.Artifacts[0].Metadata)
	}
	if got := adapter.callCount(); got != 1 {
		t.Fatalf("adapter calls = %d, want 1", got)
	}
}

func TestA2AV1BearerAgentCard(t *testing.T) {
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{PublicBaseURL: "https://bridge.example.com", BearerToken: "secret", TurnTimeout: time.Minute}
	server := newServerWithAdapters(cfg, store, map[string]AgentAdapter{"codex": &fakeAdapter{}})
	cardPath := "/codex/v1/.well-known/agent-card.json"

	request := httptest.NewRequest(http.MethodGet, cardPath, nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", response.Code)
	}

	request = httptest.NewRequest(http.MethodGet, cardPath, nil)
	request.Header.Set("Authorization", "Bearer secret")
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", response.Code)
	}
	var card a2av1.AgentCard
	if err := json.Unmarshal(response.Body.Bytes(), &card); err != nil {
		t.Fatal(err)
	}
	if len(card.SupportedInterfaces) != 1 {
		t.Fatalf("supported interfaces = %#v", card.SupportedInterfaces)
	}
	iface := card.SupportedInterfaces[0]
	if iface.URL != "https://bridge.example.com/codex/v1/invoke" || iface.ProtocolBinding != a2av1.TransportProtocolJSONRPC || iface.ProtocolVersion != a2av1.Version {
		t.Fatalf("unexpected v1 interface: %#v", iface)
	}
	const schemeName a2av1.SecuritySchemeName = "bearerAuth"
	scheme, ok := card.SecuritySchemes[schemeName].(a2av1.HTTPAuthSecurityScheme)
	if !ok || !strings.EqualFold(scheme.Scheme, "bearer") {
		t.Fatalf("unexpected bearer scheme: %#v", card.SecuritySchemes[schemeName])
	}
	if len(card.SecurityRequirements) != 1 {
		t.Fatalf("security requirements = %#v", card.SecurityRequirements)
	}
	if _, ok := card.SecurityRequirements[0][schemeName]; !ok {
		t.Fatalf("security requirements do not reference %q: %#v", schemeName, card.SecurityRequirements)
	}
	if len(card.Capabilities.Extensions) != 1 || card.Capabilities.Extensions[0].URI != executionProfileExtensionURI {
		t.Fatalf("execution-profile extension = %#v", card.Capabilities.Extensions)
	}
	extensionParams := card.Capabilities.Extensions[0].Params
	if extensionParams["instanceId"] != "local" || extensionParams["maxConcurrentTurns"] != float64(maxConcurrentTurns) {
		t.Fatalf("execution-profile extension params = %#v", extensionParams)
	}
	profiles, ok := extensionParams["profiles"].([]any)
	if !ok || len(profiles) != 1 {
		t.Fatalf("execution-profile catalog = %#v", extensionParams["profiles"])
	}
}

func TestBearerProtectsAgentCard(t *testing.T) {
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{PublicBaseURL: "http://bridge.test", BearerToken: "secret", TurnTimeout: time.Minute}
	server := newServerWithAdapters(cfg, store, map[string]AgentAdapter{"codex": &fakeAdapter{}})

	request := httptest.NewRequest(http.MethodGet, "/codex/.well-known/agent-card.json", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", response.Code)
	}

	request = httptest.NewRequest(http.MethodGet, "/codex/.well-known/agent-card.json", nil)
	request.Header.Set("Authorization", "Bearer secret")
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", response.Code)
	}
	var card a2a.AgentCard
	if err := json.Unmarshal(response.Body.Bytes(), &card); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(card.Name, "Codex") {
		t.Fatalf("unexpected card: %#v", card)
	}
}

func TestParseCodexSessionID(t *testing.T) {
	data := []byte("{\"type\":\"turn.started\"}\n{\"type\":\"thread.started\",\"thread_id\":\"thread-123\"}\n")
	got, err := parseCodexSessionID(data)
	if err != nil || got != "thread-123" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestA2AInvocationIdempotencyAndConflict(t *testing.T) {
	adapter := &fakeAdapter{}
	statePath := filepath.Join(t.TempDir(), "state.json")
	store, err := loadSessionStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{PublicBaseURL: "http://bridge.test", TurnTimeout: time.Minute}
	server := newServerWithAdapters(cfg, store, map[string]AgentAdapter{"codex": adapter})
	client := newTestClient(t, server.Handler(), false)

	message := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "same prompt"})
	message.ID = "stable-message"
	message.ContextID = "stable-context"
	for range 2 {
		result, err := client.SendMessage(t.Context(), &a2a.MessageSendParams{Message: message})
		if err != nil {
			t.Fatal(err)
		}
		task, ok := result.(*a2a.Task)
		if !ok || task.Status.State != a2a.TaskStateCompleted {
			t.Fatalf("unexpected idempotent result: %#v", result)
		}
	}
	if got := adapter.callCount(); got != 1 {
		t.Fatalf("adapter calls = %d, want 1", got)
	}

	conflicting := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "different prompt"})
	conflicting.ID = message.ID
	conflicting.ContextID = message.ContextID
	result, err := client.SendMessage(t.Context(), &a2a.MessageSendParams{Message: conflicting})
	if err != nil {
		t.Fatal(err)
	}
	task, ok := result.(*a2a.Task)
	if !ok || task.Status.State != a2a.TaskStateFailed {
		t.Fatalf("unexpected conflict result: %#v", result)
	}
	if got := adapter.callCount(); got != 1 {
		t.Fatalf("adapter calls after conflict = %d, want 1", got)
	}
	reloaded, err := loadSessionStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	record, previousSessionID, started, err := reloaded.startInvocation("codex/"+message.ContextID+"/"+message.ID, promptDigest("same prompt"), "codex/"+message.ContextID, executionOptions{})
	if err != nil || started || record.Status != invocationCompleted || record.Response != "answer: same prompt" || record.SessionID != "cli-session" || previousSessionID != "cli-session" {
		t.Fatalf("durable cached result: record=%#v previous=%q started=%v err=%v", record, previousSessionID, started, err)
	}

	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("state mode = %o, want 600", got)
	}
}

func TestSameMessageIDIsIndependentAcrossContexts(t *testing.T) {
	adapter := &fakeAdapter{}
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := newServerWithAdapters(Config{PublicBaseURL: "http://bridge.test", TurnTimeout: time.Minute}, store, map[string]AgentAdapter{"codex": adapter})
	client := newTestClient(t, server.Handler(), false)

	for _, contextID := range []string{"context-a", "context-b"} {
		message := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "same prompt"})
		message.ID = "shared-message-id"
		message.ContextID = contextID
		result, err := client.SendMessage(t.Context(), &a2a.MessageSendParams{Message: message})
		if err != nil {
			t.Fatal(err)
		}
		task, ok := result.(*a2a.Task)
		if !ok || task.Status.State != a2a.TaskStateCompleted {
			t.Fatalf("unexpected result for %s: %#v", contextID, result)
		}
	}
	if got := adapter.callCount(); got != 2 {
		t.Fatalf("adapter calls = %d, want 2", got)
	}
	if len(adapter.previous) != 2 || adapter.previous[0] != "" || adapter.previous[1] != "" {
		t.Fatalf("contexts shared a CLI session: %#v", adapter.previous)
	}
}

func TestExecutorRejectsEmptyContextID(t *testing.T) {
	adapter := &fakeAdapter{}
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	executor := &agentExecutor{
		name:        "codex",
		adapter:     adapter,
		sessions:    store,
		turnTimeout: time.Minute,
		limiter:     make(chan struct{}, 1),
	}
	message := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "prompt"})
	message.ID = "message-id"
	queue := &recordingQueue{}
	err = executor.Execute(t.Context(), &a2asrv.RequestContext{Message: message, TaskID: "task-id"}, queue)
	if err != nil {
		t.Fatal(err)
	}
	if got := adapter.callCount(); got != 0 {
		t.Fatalf("adapter calls = %d, want 0", got)
	}
	if len(queue.events) != 1 {
		t.Fatalf("failed events = %d, want 1", len(queue.events))
	}
}

func TestRequestBodyLimit(t *testing.T) {
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := newServerWithAdapters(Config{PublicBaseURL: "http://bridge.test", TurnTimeout: time.Minute}, store, map[string]AgentAdapter{"codex": &fakeAdapter{}})
	request := httptest.NewRequest(http.MethodPost, "/codex/v1/invoke", strings.NewReader(strings.Repeat("x", maxRequestBodyBytes+1)))
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("response code = %d, want %d", response.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestOversizedAgentResponseIsRejected(t *testing.T) {
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	adapter := responseAdapter{response: strings.Repeat("x", maxResponseBytes+1)}
	server := newServerWithAdapters(Config{PublicBaseURL: "http://bridge.test", TurnTimeout: time.Minute}, store, map[string]AgentAdapter{"codex": adapter})
	client := newTestClient(t, server.Handler(), false)
	message := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "prompt"})
	message.ID = "oversized-response"
	message.ContextID = "response-context"
	result, err := client.SendMessage(t.Context(), &a2a.MessageSendParams{Message: message})
	if err != nil {
		t.Fatal(err)
	}
	task, ok := result.(*a2a.Task)
	if !ok || task.Status.State != a2a.TaskStateFailed {
		t.Fatalf("unexpected oversized-response result: %#v", result)
	}
	record, ok := store.invocation("codex/" + message.ContextID + "/" + message.ID)
	if !ok || record.Status != invocationFailed || record.Response != "" {
		t.Fatalf("oversized response was persisted: %#v", record)
	}
}

func TestExecutorRejectsConcurrentTurn(t *testing.T) {
	adapter := &gateAdapter{started: make(chan struct{}), release: make(chan struct{})}
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	executor := &agentExecutor{
		name:        "codex",
		adapter:     adapter,
		sessions:    store,
		turnTimeout: time.Minute,
		limiter:     make(chan struct{}, 1),
	}
	first := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "first"})
	first.ID = "first-message"
	first.ContextID = "first-context"
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- executor.Execute(t.Context(), &a2asrv.RequestContext{Message: first, TaskID: "first-task", ContextID: first.ContextID}, &recordingQueue{})
	}()
	select {
	case <-adapter.started:
	case <-time.After(time.Second):
		t.Fatal("first turn did not start")
	}

	second := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "second"})
	second.ID = "second-message"
	second.ContextID = "second-context"
	secondQueue := &recordingQueue{}
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- executor.Execute(t.Context(), &a2asrv.RequestContext{Message: second, TaskID: "second-task", ContextID: second.ContextID}, secondQueue)
	}()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("concurrent turn was not rejected promptly")
	}
	if got := adapter.callCount(); got != 1 {
		t.Fatalf("adapter calls = %d, want 1", got)
	}
	if len(secondQueue.events) != 1 {
		t.Fatalf("busy events = %d, want 1", len(secondQueue.events))
	}

	close(adapter.release)
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("first turn did not finish")
	}
}

func TestRunningInvocationBecomesUnknownAfterRestart(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	store, err := loadSessionStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	key := "codex/message-id"
	digest := promptDigest("prompt")
	if _, _, started, err := store.startInvocation(key, digest, "codex/context", executionOptions{}); err != nil || !started {
		t.Fatalf("start invocation: started=%v err=%v", started, err)
	}

	reloaded, err := loadSessionStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	record, ok := reloaded.invocation(key)
	if !ok || record.Status != invocationUnknownOutcome || record.Error != unknownOutcomeMessage {
		t.Fatalf("unexpected restarted record: %#v", record)
	}
	returned, _, started, err := reloaded.startInvocation(key, digest, "codex/context", executionOptions{})
	if err != nil || started || returned.Status != invocationUnknownOutcome {
		t.Fatalf("unknown invocation was not closed: record=%#v started=%v err=%v", returned, started, err)
	}
}

func TestLegacySessionStateIsAcceptedAndProtected(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "sessions.json")
	if err := os.WriteFile(statePath, []byte(`{"codex/context":"old-session"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := loadSessionStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	_, previous, started, err := store.startInvocation("codex/message", promptDigest("prompt"), "codex/context", executionOptions{})
	if err != nil || !started || previous != "old-session" {
		t.Fatalf("legacy session: previous=%q started=%v err=%v", previous, started, err)
	}
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("state mode = %o, want 600", got)
	}
}

func TestA2ACancellationCancelsAdapterContext(t *testing.T) {
	adapter := &blockingAdapter{started: make(chan struct{}), canceled: make(chan struct{})}
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{PublicBaseURL: "http://bridge.test", TurnTimeout: time.Minute}
	server := newServerWithAdapters(cfg, store, map[string]AgentAdapter{"codex": adapter})
	client := newTestClient(t, server.Handler(), true)

	message := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: "block"})
	message.ID = "cancel-message"
	message.ContextID = "cancel-context"
	result, err := client.SendMessage(t.Context(), &a2a.MessageSendParams{Message: message})
	if err != nil {
		t.Fatal(err)
	}
	task, ok := result.(*a2a.Task)
	if !ok {
		t.Fatalf("unexpected polling result: %#v", result)
	}
	select {
	case <-adapter.started:
	case <-time.After(5 * time.Second):
		t.Fatal("adapter did not start")
	}

	canceledTask, err := client.CancelTask(t.Context(), &a2a.TaskIDParams{ID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	if canceledTask.Status.State != a2a.TaskStateCanceled {
		t.Fatalf("cancel state = %s, want canceled", canceledTask.Status.State)
	}
	select {
	case <-adapter.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("adapter context was not canceled")
	}
	record, ok := store.invocation("codex/" + message.ContextID + "/" + message.ID)
	if !ok || record.Status != invocationCanceled {
		t.Fatalf("unexpected canceled invocation: %#v", record)
	}
}

func TestRunProcessCancellationStopsProcess(t *testing.T) {
	directory := t.TempDir()
	script := filepath.Join(directory, "blocking-client")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho $$ > \"$1\"\nwhile :; do sleep 1; done\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	pidPath := filepath.Join(directory, "pid")
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		_, err := runProcess(ctx, script, []string{pidPath}, directory, "")
		result <- err
	}()

	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(pidPath)
		if err == nil {
			pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("client process did not start")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("runProcess error = %v, want context cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("client process did not stop")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("client process %d is still running: %v", pid, err)
	}
}

func TestOnlyAvailableAdaptersAreExposed(t *testing.T) {
	directory := t.TempDir()
	availableBinary := filepath.Join(directory, "available-client")
	if err := os.WriteFile(availableBinary, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	missingBinary := filepath.Join(directory, "missing-client")
	for _, available := range []string{"codex", "claude"} {
		t.Run(available, func(t *testing.T) {
			cfg := Config{
				PublicBaseURL: "http://bridge.test",
				Workspace:     directory,
				StateFile:     filepath.Join(directory, "state-"+available+".json"),
				TurnTimeout:   time.Minute,
				CodexBinary:   missingBinary,
				ClaudeBinary:  missingBinary,
			}
			if available == "codex" {
				cfg.CodexBinary = availableBinary
			} else {
				cfg.ClaudeBinary = availableBinary
			}
			server, err := NewServer(cfg)
			if err != nil {
				t.Fatal(err)
			}
			for name, path := range map[string]string{
				"codex":  "/codex/.well-known/agent-card.json",
				"claude": "/claude/.well-known/agent-card.json",
			} {
				want := http.StatusNotFound
				if name == available {
					want = http.StatusOK
				}
				response := httptest.NewRecorder()
				server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
				if response.Code != want {
					t.Fatalf("GET %s = %d, want %d", path, response.Code, want)
				}
			}
		})
	}

	cfg := Config{
		PublicBaseURL: "http://bridge.test",
		Workspace:     directory,
		StateFile:     filepath.Join(directory, "state-none.json"),
		TurnTimeout:   time.Minute,
		CodexBinary:   missingBinary,
		ClaudeBinary:  missingBinary,
	}
	if _, err := NewServer(cfg); err == nil || !strings.Contains(err.Error(), "no local agent CLI is available") {
		t.Fatalf("NewServer without adapters error = %v", err)
	}
}

func TestWorkspaceMustBeExistingDirectory(t *testing.T) {
	if _, err := resolveWorkspace(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected missing workspace to fail")
	}
	file := filepath.Join(t.TempDir(), "workspace-file")
	if err := os.WriteFile(file, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveWorkspace(file); err == nil {
		t.Fatal("expected file workspace to fail")
	}
}

func TestCodexArgumentsRequireGitRepository(t *testing.T) {
	adapter := &codexAdapter{sandbox: "workspace-write"}
	for _, args := range [][]string{
		adapter.args("", "/tmp/output", executionOptions{}, invocationInstruction{}),
		adapter.args("session", "/tmp/output", executionOptions{}, invocationInstruction{}),
	} {
		if strings.Contains(strings.Join(args, " "), "--skip-git-repo-check") {
			t.Fatalf("unsafe Codex arguments: %#v", args)
		}
	}
}

type handlerRoundTripper struct {
	handler http.Handler
}

func (r handlerRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	response := httptest.NewRecorder()
	r.handler.ServeHTTP(response, request)
	return response.Result(), nil
}

func newHandlerHTTPClient(handler http.Handler) *http.Client {
	return &http.Client{Transport: handlerRoundTripper{handler: handler}}
}

func newTestClient(t *testing.T, handler http.Handler, polling bool) *a2aclient.Client {
	t.Helper()
	client, err := a2aclient.NewFromEndpoints(t.Context(), []a2a.AgentInterface{{
		Transport: a2a.TransportProtocolJSONRPC,
		URL:       "http://bridge.test/codex/invoke",
	}}, a2aclient.WithJSONRPCTransport(newHandlerHTTPClient(handler)), a2aclient.WithConfig(a2aclient.Config{Polling: polling}))
	if err != nil {
		t.Fatal(err)
	}
	return client
}
