package managed

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestValidateDesiredStateAcceptsClusterReferencesAgainstOwnerCapacity(t *testing.T) {
	owner := desiredTestOwner(t, 2)
	desired := desiredTestState(2)

	if err := ValidateDesiredState(owner, desired); err != nil {
		t.Fatalf("ValidateDesiredState() error = %v", err)
	}
	first, err := desired.Slots[0].Digest()
	if err != nil {
		t.Fatalf("Digest() error = %v", err)
	}
	second, err := desired.Slots[0].Digest()
	if err != nil {
		t.Fatalf("Digest(second) error = %v", err)
	}
	if first != second || !desiredDigestPattern.MatchString(first) {
		t.Fatalf("digests = %q and %q", first, second)
	}
	stateDigest, err := desired.Digest()
	if err != nil || !desiredDigestPattern.MatchString(stateDigest) {
		t.Fatalf("DesiredState.Digest() = %q, %v", stateDigest, err)
	}
}

func TestDesiredStateCannotOverrideOwnerRuntimeBoundary(t *testing.T) {
	desiredType := reflect.TypeOf(DesiredSlot{})
	for _, forbidden := range []string{
		"Runtime", "Launcher", "Root", "AllowedRoots", "Workspace", "Executable",
		"Command", "Arguments", "Environment", "Endpoint", "URL", "Credential",
		"Capability", "Instruction", "ProviderAuth",
	} {
		if _, exists := desiredType.FieldByName(forbidden); exists {
			t.Fatalf("DesiredSlot unexpectedly exposes owner/security field %q", forbidden)
		}
	}

	actionType := reflect.TypeOf(ReconcileAction{})
	for _, forbidden := range []string{"Root", "Workspace", "Executable", "Command", "Environment", "Endpoint", "Credential"} {
		if _, exists := actionType.FieldByName(forbidden); exists {
			t.Fatalf("ReconcileAction unexpectedly exposes local/security field %q", forbidden)
		}
	}

	owner := desiredTestOwner(t, 1)
	desired := desiredTestState(1)
	plan, err := BuildReconcilePlan(owner, desired, ObservedState{Slots: []ObservedSlot{}})
	if err != nil {
		t.Fatalf("BuildReconcilePlan() error = %v", err)
	}
	if len(plan.Actions) != 1 {
		t.Fatalf("actions = %#v", plan.Actions)
	}
	action := plan.Actions[0]
	if action.Runtime != materialize.ProviderCodex || action.Launcher != runner.ModeNative || action.SlotProfileID != "codex-native" {
		t.Fatalf("runtime/launcher/slot-profile = %q/%q/%q, want owner codex/native/codex-native", action.Runtime, action.Launcher, action.SlotProfileID)
	}
}

func TestReconcileDerivesDockerClaudeLauncherFromOwnerCapacity(t *testing.T) {
	root := filepath.Join(t.TempDir(), "managed-private-root")
	owner := Config{
		Version: ConfigVersionV3,
		Capacities: []Capacity{{
			ID: "claude", Runtime: materialize.ProviderClaude, Launcher: runner.ModeDocker,
			SlotProfileID: "claude-container", Slots: 1, Root: root,
		}},
	}
	desired := desiredTestState(1)
	desired.Slots[0].SlotID = "claude-0000"
	desired.Slots[0].AssignmentID = "claude-assignment"
	desired.Slots[0].AgentID = "claude-agent"
	desired.Slots[0].Model = "claude-opus"
	desired.Slots[0].Effort = "high"

	plan, err := BuildReconcilePlan(owner, desired, ObservedState{Slots: []ObservedSlot{}})
	if err != nil {
		t.Fatalf("BuildReconcilePlan() error = %v", err)
	}
	if len(plan.Actions) != 1 || plan.Actions[0].Runtime != materialize.ProviderClaude || plan.Actions[0].Launcher != runner.ModeDocker || plan.Actions[0].SlotProfileID != "claude-container" {
		t.Fatalf("actions = %#v, want owner-selected claude/docker", plan.Actions)
	}
}

func TestValidateDesiredStateRejectsInvalidOrMutableClusterInputs(t *testing.T) {
	owner := desiredTestOwner(t, 2)
	tests := []struct {
		name   string
		mutate func(*DesiredState)
		want   string
	}{
		{name: "version", mutate: func(state *DesiredState) { state.Version = "v2" }, want: "version must be"},
		{name: "generation", mutate: func(state *DesiredState) { state.Generation = 0 }, want: "generation must be greater"},
		{name: "nil slots", mutate: func(state *DesiredState) { state.Slots = nil }, want: "slots must be an explicit array"},
		{name: "unknown slot", mutate: func(state *DesiredState) { state.Slots[1].SlotID = "codex-9999" }, want: "is not advertised"},
		{name: "unsorted slots", mutate: func(state *DesiredState) { state.Slots[0], state.Slots[1] = state.Slots[1], state.Slots[0] }, want: "sorted and unique"},
		{name: "duplicate assignment", mutate: func(state *DesiredState) { state.Slots[1].AssignmentID = state.Slots[0].AssignmentID }, want: "bound to both"},
		{name: "agent URL", mutate: func(state *DesiredState) { state.Slots[0].AgentID = "https://agent.example" }, want: "agent ID must be a lowercase logical ID"},
		{name: "mutable config", mutate: func(state *DesiredState) { state.Slots[0].ConfigRevision = "latest" }, want: "64 lowercase hexadecimal"},
		{name: "uppercase config", mutate: func(state *DesiredState) { state.Slots[0].ConfigRevision = strings.Repeat("A", 64) }, want: "64 lowercase hexadecimal"},
		{name: "model whitespace", mutate: func(state *DesiredState) { state.Slots[0].Model = "gpt 5" }, want: "must not contain control or whitespace"},
		{name: "effort casing", mutate: func(state *DesiredState) { state.Slots[0].Effort = "High" }, want: "lowercase runtime capability"},
		{name: "nil skills", mutate: func(state *DesiredState) { state.Slots[0].Skills = nil }, want: "skills must be an explicit array"},
		{name: "mutable skill", mutate: func(state *DesiredState) { state.Slots[0].Skills[0].Revision = "main" }, want: "skills revision must be"},
		{name: "duplicate skills", mutate: func(state *DesiredState) {
			state.Slots[0].Skills = append(state.Slots[0].Skills, state.Slots[0].Skills[0])
		}, want: "skills must be sorted and unique"},
		{name: "nil grants", mutate: func(state *DesiredState) { state.Slots[0].MCPGrants = nil }, want: "MCP grants must be an explicit array"},
		{name: "invalid grant", mutate: func(state *DesiredState) { state.Slots[0].MCPGrants[0].ID = "https://mcp.example" }, want: "MCP grant ID"},
		{name: "no grant tools", mutate: func(state *DesiredState) { state.Slots[0].MCPGrants[0].Tools = nil }, want: "explicit tool allowlist"},
		{name: "duplicate tools", mutate: func(state *DesiredState) { state.Slots[0].MCPGrants[0].Tools = []string{"lookup", "lookup"} }, want: "tools must be sorted and unique"},
		{name: "nil memory", mutate: func(state *DesiredState) { state.Slots[0].MemoryRefs = nil }, want: "memory refs must be an explicit array"},
		{name: "mutable memory", mutate: func(state *DesiredState) { state.Slots[0].MemoryRefs[0].Revision = "current" }, want: "memory refs revision must be"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			desired := desiredTestState(2)
			test.mutate(&desired)
			err := ValidateDesiredState(owner, desired)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ValidateDesiredState() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestDesiredSlotDigestFencesEveryClusterAuthorityField(t *testing.T) {
	base := desiredTestSlot(0)
	baseDigest := desiredDigest(t, base)
	tests := []struct {
		name   string
		mutate func(*DesiredSlot)
	}{
		{name: "slot", mutate: func(slot *DesiredSlot) { slot.SlotID = "codex-0001" }},
		{name: "assignment", mutate: func(slot *DesiredSlot) { slot.AssignmentID = "assignment-z" }},
		{name: "agent", mutate: func(slot *DesiredSlot) { slot.AgentID = "agent-z" }},
		{name: "config revision", mutate: func(slot *DesiredSlot) { slot.ConfigRevision = strings.Repeat("9", 64) }},
		{name: "model", mutate: func(slot *DesiredSlot) { slot.Model = "gpt-5.6" }},
		{name: "effort", mutate: func(slot *DesiredSlot) { slot.Effort = "xhigh" }},
		{name: "skills", mutate: func(slot *DesiredSlot) { slot.Skills[0].Revision = strings.Repeat("8", 64) }},
		{name: "MCP", mutate: func(slot *DesiredSlot) { slot.MCPGrants[0].Tools = []string{"lookup", "search"} }},
		{name: "memory", mutate: func(slot *DesiredSlot) { slot.MemoryRefs[0].Revision = strings.Repeat("7", 64) }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			changed := cloneDesiredSlot(base)
			test.mutate(&changed)
			if digest := desiredDigest(t, changed); digest == baseDigest {
				t.Fatalf("Digest() did not change for %s", test.name)
			}
		})
	}
}

func TestDesiredStateDigestFencesGenerationAndCompleteSlotSet(t *testing.T) {
	base := desiredTestState(1)
	baseDigest, err := base.Digest()
	if err != nil {
		t.Fatalf("Digest() error = %v", err)
	}
	newGeneration := desiredTestState(1)
	newGeneration.Generation++
	newGenerationDigest, err := newGeneration.Digest()
	if err != nil {
		t.Fatalf("Digest(new generation) error = %v", err)
	}
	newSlot := desiredTestState(2)
	newSlotDigest, err := newSlot.Digest()
	if err != nil {
		t.Fatalf("Digest(new slot) error = %v", err)
	}
	if baseDigest == newGenerationDigest || baseDigest == newSlotDigest || newGenerationDigest == newSlotDigest {
		t.Fatalf("desired-state digests do not fence complete generation: %q %q %q", baseDigest, newGenerationDigest, newSlotDigest)
	}
}

func TestDesiredDiagnosticsRedactClusterContents(t *testing.T) {
	desired := desiredTestState(1)
	output := fmt.Sprint(desired) + "\n" + fmt.Sprint(desired.Slots[0])
	for _, forbidden := range []string{
		desired.Slots[0].AssignmentID,
		desired.Slots[0].AgentID,
		desired.Slots[0].ConfigRevision,
		desired.Slots[0].Model,
		desired.Slots[0].Effort,
		desired.Slots[0].Skills[0].ID,
		desired.Slots[0].MCPGrants[0].ID,
		desired.Slots[0].MCPGrants[0].Tools[0],
		desired.Slots[0].MemoryRefs[0].ID,
	} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("redacted diagnostic contains %q: %s", forbidden, output)
		}
	}
	if !strings.Contains(output, "slots=1") || !strings.Contains(output, "slot=codex-0000") {
		t.Fatalf("redacted diagnostic lacks routing summary: %s", output)
	}
}

func desiredTestOwner(t *testing.T, slots int) Config {
	t.Helper()
	return Config{
		Version: ConfigVersionV3,
		Capacities: []Capacity{{
			ID: "codex", Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative,
			SlotProfileID: "codex-native", Slots: slots, Root: filepath.Join(t.TempDir(), "managed-private-root"),
		}},
	}
}

func desiredTestState(slots int) DesiredState {
	desired := DesiredState{Version: DesiredStateVersionV1, Generation: 7, Slots: make([]DesiredSlot, slots)}
	for index := range desired.Slots {
		desired.Slots[index] = desiredTestSlot(index)
	}
	return desired
}

func desiredTestSlot(index int) DesiredSlot {
	return DesiredSlot{
		SlotID:         fmt.Sprintf("codex-%04d", index),
		AssignmentID:   fmt.Sprintf("assignment-%04d", index),
		AgentID:        fmt.Sprintf("agent-%04d", index),
		ConfigRevision: strings.Repeat("a", 64),
		Model:          "gpt-5",
		Effort:         "high",
		Skills: []RevisionedRef{{
			ID: "code-review", Revision: strings.Repeat("b", 64),
		}},
		MCPGrants: []LogicalMCPGrant{{
			ID: "mcp-" + strings.Repeat("c", 64), Tools: []string{"lookup"},
		}},
		MemoryRefs: []RevisionedRef{{
			ID: "project-memory", Revision: strings.Repeat("d", 64),
		}},
	}
}

func desiredDigest(t *testing.T, slot DesiredSlot) string {
	t.Helper()
	digest, err := slot.Digest()
	if err != nil {
		t.Fatalf("Digest() error = %v", err)
	}
	return digest
}
