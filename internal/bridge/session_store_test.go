package bridge

import (
	"fmt"
	"path/filepath"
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
	if _, _, started, err := store.startInvocation("new", "digest", "codex/context"); err != nil || !started {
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
	if _, _, _, err := store.startInvocation("new", "digest", "codex/new-context"); err == nil {
		t.Fatal("expected session retention limit error")
	}
}
