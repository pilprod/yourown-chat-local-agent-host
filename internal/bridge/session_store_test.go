package bridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionStorePrunesOldTerminalInvocations(t *testing.T) {
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range maxInvocationRecords {
		key := fmt.Sprintf("old-%03d", i)
		store.state.Invocations[key] = invocationRecord{
			PromptDigest: "digest",
			Status:       invocationCompleted,
			UpdatedAt:    int64(i + 1),
		}
	}
	if _, _, started, err := store.startInvocation("new", "digest", "codex/context", executionOptions{}); err != nil || !started {
		t.Fatalf("startInvocation() started=%v err=%v", started, err)
	}
	if got := len(store.state.Invocations); got != maxInvocationRecords {
		t.Fatalf("invocation count = %d, want %d", got, maxInvocationRecords)
	}
	if _, exists := store.state.Invocations["old-000"]; exists {
		t.Fatal("oldest terminal invocation was not pruned")
	}
	if _, exists := store.state.Invocations["new"]; !exists {
		t.Fatal("new invocation was not retained")
	}
}

func TestSessionStoreRejectsUnboundedContexts(t *testing.T) {
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range maxSessionRecords {
		store.state.Sessions[fmt.Sprintf("codex/context-%03d", i)] = "session"
	}
	if _, _, _, err := store.startInvocation("new", "digest", "codex/new-context", executionOptions{}); err == nil {
		t.Fatal("expected session retention limit error")
	}
}

func TestSessionStorePersistsInvocationOptionsAndSessionProfile(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	store, err := loadSessionStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	options := executionOptions{Model: "codex-model", Effort: "high", Speed: "fast"}
	record, previousSessionID, started, err := store.startInvocation("codex/context/message", "request-digest", "codex/context", options)
	if err != nil || !started || previousSessionID != "" {
		t.Fatalf("startInvocation() record=%#v previous=%q started=%v err=%v", record, previousSessionID, started, err)
	}
	if record.Options != options {
		t.Fatalf("invocation options = %#v, want %#v", record.Options, options)
	}
	if err := store.finishInvocation("codex/context/message", "codex/context", invocationCompleted, "answer", "cli-session", "", options, true, externalProfilePin{}, false); err != nil {
		t.Fatal(err)
	}

	reloaded, err := loadSessionStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	sessionID, profile, profileKnown, _, externalKnown := reloaded.executionContext("codex/context")
	if sessionID != "cli-session" || !profileKnown || profile != options.sessionProfile() || externalKnown {
		t.Fatalf("executionContext() session=%q profile=%#v known=%v", sessionID, profile, profileKnown)
	}
	persisted, ok := reloaded.invocation("codex/context/message")
	if !ok || persisted.Options != options || persisted.Status != invocationCompleted {
		t.Fatalf("persisted invocation = %#v, exists=%v", persisted, ok)
	}
}

func TestSessionStorePersistsExternalProfilePinWithoutInstruction(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	store, err := loadSessionStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	profile := testExternalProfile(strings.Repeat("a", 64), "sensitive higher-priority instruction")
	pin := profile.pin()
	if _, _, started, err := store.startInvocation("codex/context/message", "canonical-invocation-digest", "codex/context", executionOptions{}); err != nil || !started {
		t.Fatalf("startInvocation() started=%v err=%v", started, err)
	}
	if err := store.finishInvocation("codex/context/message", "codex/context", invocationCompleted, "answer", "cli-session", "", executionOptions{}, false, pin, true); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(profile.Instruction)) {
		t.Fatal("external instruction was persisted in local state")
	}
	reloaded, err := loadSessionStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	sessionID, _, _, storedPin, known := reloaded.executionContext("codex/context")
	if sessionID != "cli-session" || !known || storedPin != pin {
		t.Fatalf("external execution context session=%q pin=%#v known=%v", sessionID, storedPin, known)
	}
}

func TestSessionStoreMigratesV2StateWithoutSessionProfiles(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	state := map[string]any{
		"version": previousStateVersion,
		"sessions": map[string]string{
			"codex/legacy-context": "legacy-session",
		},
		"invocations": map[string]any{
			"codex/legacy-context/legacy-message": map[string]any{
				"promptDigest": "legacy-digest",
				"status":       invocationCompleted,
				"response":     "cached answer",
			},
		},
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := loadSessionStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if store.state.Version != stateVersion {
		t.Fatalf("migrated state version = %d, want %d", store.state.Version, stateVersion)
	}
	sessionID, profile, profileKnown, _, externalKnown := store.executionContext("codex/legacy-context")
	if sessionID != "legacy-session" || profileKnown || profile != (sessionProfile{}) || externalKnown {
		t.Fatalf("legacy executionContext() session=%q profile=%#v known=%v", sessionID, profile, profileKnown)
	}
	record, previousSessionID, started, err := store.startInvocation(
		"codex/legacy-context/legacy-message",
		"legacy-digest",
		"codex/legacy-context",
		executionOptions{},
	)
	if err != nil || started || previousSessionID != "legacy-session" || record.Options != (executionOptions{}) || record.Response != "cached answer" {
		t.Fatalf("legacy invocation record=%#v previous=%q started=%v err=%v", record, previousSessionID, started, err)
	}
}

func TestSessionStoreRejectsInvocationOptionConflict(t *testing.T) {
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	first := executionOptions{Model: "codex-model", Effort: "high", Speed: "standard"}
	if _, _, started, err := store.startInvocation("key", "digest", "codex/context", first); err != nil || !started {
		t.Fatalf("first startInvocation() started=%v err=%v", started, err)
	}
	second := first
	second.Speed = "fast"
	if _, _, _, err := store.startInvocation("key", "digest", "codex/context", second); err == nil {
		t.Fatal("expected execution options conflict")
	}
}

func TestSessionStoreFinishRollsBackProfileOnPersistenceFailure(t *testing.T) {
	directory := t.TempDir()
	store, err := loadSessionStore(filepath.Join(directory, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	options := executionOptions{Model: "codex-model", Effort: "high", Speed: "fast"}
	if _, _, started, err := store.startInvocation("key", "digest", "codex/context", options); err != nil || !started {
		t.Fatalf("startInvocation() started=%v err=%v", started, err)
	}

	blocker := filepath.Join(directory, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	store.path = filepath.Join(blocker, "state.json")
	if err := store.finishInvocation("key", "codex/context", invocationCompleted, "answer", "cli-session", "", options, true, externalProfilePin{}, false); err == nil {
		t.Fatal("expected persistence failure")
	}

	record, ok := store.invocation("key")
	if !ok || record.Status != invocationRunning || record.Response != "" || record.SessionID != "" {
		t.Fatalf("invocation rollback failed: %#v, exists=%v", record, ok)
	}
	sessionID, profile, profileKnown, _, externalKnown := store.executionContext("codex/context")
	if sessionID != "" || profileKnown || profile != (sessionProfile{}) || externalKnown {
		t.Fatalf("execution context rollback failed: session=%q profile=%#v known=%v", sessionID, profile, profileKnown)
	}
}

func TestSessionStoreDoesNotPinProfileWhenDisabled(t *testing.T) {
	store, err := loadSessionStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	options := executionOptions{Model: "codex-model", Effort: "high", Speed: "standard"}
	if _, _, started, err := store.startInvocation("key", "digest", "codex/context", options); err != nil || !started {
		t.Fatalf("startInvocation() started=%v err=%v", started, err)
	}
	if err := store.finishInvocation("key", "codex/context", invocationCompleted, "answer", "cli-session", "", options, false, externalProfilePin{}, false); err != nil {
		t.Fatal(err)
	}
	sessionID, profile, profileKnown, _, externalKnown := store.executionContext("codex/context")
	if sessionID != "cli-session" || profileKnown || profile != (sessionProfile{}) || externalKnown {
		t.Fatalf("executionContext() session=%q profile=%#v known=%v", sessionID, profile, profileKnown)
	}
}

func TestSessionStoreStartRollsBackPruningOnPersistenceFailure(t *testing.T) {
	directory := t.TempDir()
	store, err := loadSessionStore(filepath.Join(directory, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range maxInvocationRecords {
		key := fmt.Sprintf("old-%03d", i)
		store.state.Invocations[key] = invocationRecord{
			PromptDigest: "digest",
			Status:       invocationCompleted,
			UpdatedAt:    int64(i + 1),
		}
	}

	blocker := filepath.Join(directory, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	store.path = filepath.Join(blocker, "state.json")
	options := executionOptions{Model: "codex-model", Effort: "high", Speed: "fast"}
	if _, _, _, err := store.startInvocation("new", "new-digest", "codex/context", options); err == nil {
		t.Fatal("expected persistence failure")
	}
	if got := len(store.state.Invocations); got != maxInvocationRecords {
		t.Fatalf("invocation count after rollback = %d, want %d", got, maxInvocationRecords)
	}
	if _, exists := store.state.Invocations["new"]; exists {
		t.Fatal("failed invocation reservation was retained")
	}
	if _, exists := store.state.Invocations["old-000"]; !exists {
		t.Fatal("pruned invocation was not restored")
	}
}
