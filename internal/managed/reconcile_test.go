package managed

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestBuildReconcilePlanProducesOneDeterministicNextActionPerSlot(t *testing.T) {
	owner := desiredTestOwner(t, 7)
	desired := desiredTestState(6)
	digests := make([]string, len(desired.Slots))
	for index, slot := range desired.Slots {
		digests[index] = desiredDigest(t, slot)
	}
	observed := acceptedObserved(t, desired, []ObservedSlot{
		{SlotID: "codex-0000", DesiredDigest: "sha256:" + strings.Repeat("0", 64), Phase: ObservedRunning},
		{SlotID: "codex-0001", DesiredDigest: digests[1], Phase: ObservedPrepared},
		{SlotID: "codex-0002", DesiredDigest: digests[2], Phase: ObservedStarting},
		{SlotID: "codex-0003", DesiredDigest: digests[3], Phase: ObservedRunning},
		{SlotID: "codex-0004", DesiredDigest: digests[4], Phase: ObservedFailed},
		{SlotID: "codex-0006", DesiredDigest: "sha256:" + strings.Repeat("6", 64), Phase: ObservedRunning},
	})

	first, err := BuildReconcilePlan(owner, desired, observed)
	if err != nil {
		t.Fatalf("BuildReconcilePlan() error = %v", err)
	}
	second, err := BuildReconcilePlan(owner, desired, observed)
	if err != nil {
		t.Fatalf("BuildReconcilePlan(second) error = %v", err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("plans differ:\nfirst=%#v\nsecond=%#v", first, second)
	}
	if first.Unchanged != 1 || first.DesiredGeneration != desired.Generation {
		t.Fatalf("plan summary = %#v", first)
	}

	want := []struct {
		slot   string
		kind   ActionKind
		reason ActionReason
	}{
		{slot: "codex-0000", kind: ActionStop, reason: ReasonDesiredChanged},
		{slot: "codex-0001", kind: ActionStart, reason: ReasonPrepared},
		{slot: "codex-0002", kind: ActionWait, reason: ReasonTransitioning},
		{slot: "codex-0004", kind: ActionStop, reason: ReasonFailed},
		{slot: "codex-0005", kind: ActionPrepare, reason: ReasonSlotAbsent},
		{slot: "codex-0006", kind: ActionStop, reason: ReasonNotDesired},
	}
	if len(first.Actions) != len(want) {
		t.Fatalf("actions = %#v", first.Actions)
	}
	for index, expected := range want {
		action := first.Actions[index]
		if action.SlotID != expected.slot || action.Kind != expected.kind || action.Reason != expected.reason {
			t.Fatalf("action[%d] = %#v, want slot=%s kind=%s reason=%s", index, action, expected.slot, expected.kind, expected.reason)
		}
		wantDesired := action.Kind == ActionPrepare || action.Kind == ActionStart
		if (action.Desired != nil) != wantDesired {
			t.Fatalf("action[%d] Desired = %#v", index, action.Desired)
		}
	}
	if first.Actions[0].ExpectedObservedDigest != observed.Slots[0].DesiredDigest || first.Actions[0].DesiredDigest != digests[0] {
		t.Fatalf("replacement action is not fenced: %#v", first.Actions[0])
	}
	if first.Actions[4].ExpectedObservedDigest != "" || first.Actions[4].ExpectedObservedPhase != "" {
		t.Fatalf("prepare action does not require absence: %#v", first.Actions[4])
	}
}

func TestBuildReconcilePlanFencesReplacementAcrossPasses(t *testing.T) {
	owner := desiredTestOwner(t, 1)
	desired := desiredTestState(1)
	digest := desiredDigest(t, desired.Slots[0])

	stale := acceptedObserved(t, desired, []ObservedSlot{{
		SlotID: "codex-0000", DesiredDigest: "sha256:" + strings.Repeat("e", 64), Phase: ObservedRunning,
	}})
	stop, err := BuildReconcilePlan(owner, desired, stale)
	if err != nil {
		t.Fatalf("BuildReconcilePlan(stale) error = %v", err)
	}
	assertSingleAction(t, stop, ActionStop, ReasonDesiredChanged)

	stopping := stale
	stopping.Slots[0].Phase = ObservedStopping
	wait, err := BuildReconcilePlan(owner, desired, stopping)
	if err != nil {
		t.Fatalf("BuildReconcilePlan(stopping) error = %v", err)
	}
	assertSingleAction(t, wait, ActionWait, ReasonDesiredChanged)

	prepare, err := BuildReconcilePlan(owner, desired, ObservedState{Slots: []ObservedSlot{}})
	if err != nil {
		t.Fatalf("BuildReconcilePlan(absent) error = %v", err)
	}
	assertSingleAction(t, prepare, ActionPrepare, ReasonSlotAbsent)

	prepared := acceptedObserved(t, desired, []ObservedSlot{{SlotID: "codex-0000", DesiredDigest: digest, Phase: ObservedPrepared}})
	start, err := BuildReconcilePlan(owner, desired, prepared)
	if err != nil {
		t.Fatalf("BuildReconcilePlan(prepared) error = %v", err)
	}
	assertSingleAction(t, start, ActionStart, ReasonPrepared)

	running := acceptedObserved(t, desired, []ObservedSlot{{SlotID: "codex-0000", DesiredDigest: digest, Phase: ObservedRunning}})
	ready, err := BuildReconcilePlan(owner, desired, running)
	if err != nil {
		t.Fatalf("BuildReconcilePlan(running) error = %v", err)
	}
	if len(ready.Actions) != 0 || ready.Unchanged != 1 {
		t.Fatalf("ready plan = %#v", ready)
	}
}

func TestBuildReconcilePlanDeepCopiesDesiredActions(t *testing.T) {
	owner := desiredTestOwner(t, 1)
	desired := desiredTestState(1)
	plan, err := BuildReconcilePlan(owner, desired, ObservedState{Slots: []ObservedSlot{}})
	if err != nil {
		t.Fatalf("BuildReconcilePlan() error = %v", err)
	}
	before := plan.Actions[0].Desired.AgentID
	desired.Slots[0].AgentID = "mutated-agent"
	desired.Slots[0].Skills[0].ID = "mutated-skill"
	desired.Slots[0].MCPGrants[0].Tools[0] = "mutated-tool"
	if plan.Actions[0].Desired.AgentID != before || plan.Actions[0].Desired.Skills[0].ID == "mutated-skill" || plan.Actions[0].Desired.MCPGrants[0].Tools[0] == "mutated-tool" {
		t.Fatalf("reconcile action aliases caller desired state: %#v", plan.Actions[0].Desired)
	}
}

func TestBuildReconcilePlanRejectsAmbiguousObservedState(t *testing.T) {
	owner := desiredTestOwner(t, 2)
	desired := desiredTestState(1)
	digest := desiredDigest(t, desired.Slots[0])
	tests := []struct {
		name     string
		observed ObservedState
		want     string
	}{
		{name: "nil", observed: ObservedState{}, want: "slots must be an explicit array"},
		{name: "unknown", observed: acceptedObserved(t, desired, []ObservedSlot{{SlotID: "codex-9999", DesiredDigest: digest, Phase: ObservedRunning}}), want: "is not advertised"},
		{name: "bad digest", observed: acceptedObserved(t, desired, []ObservedSlot{{SlotID: "codex-0000", DesiredDigest: "latest", Phase: ObservedRunning}}), want: "desired digest is invalid"},
		{name: "bad phase", observed: acceptedObserved(t, desired, []ObservedSlot{{SlotID: "codex-0000", DesiredDigest: digest, Phase: "ready"}}), want: "phase \"ready\" is invalid"},
		{name: "duplicate", observed: acceptedObserved(t, desired, []ObservedSlot{
			{SlotID: "codex-0000", DesiredDigest: digest, Phase: ObservedRunning},
			{SlotID: "codex-0000", DesiredDigest: digest, Phase: ObservedRunning},
		}), want: "sorted and unique"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := BuildReconcilePlan(owner, desired, test.observed)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("BuildReconcilePlan() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestBuildReconcilePlanRejectsReplayAndSameGenerationEquivocation(t *testing.T) {
	owner := desiredTestOwner(t, 1)
	desired := desiredTestState(1)
	accepted := acceptedObserved(t, desired, []ObservedSlot{})

	older := desired
	older.Generation--
	_, err := BuildReconcilePlan(owner, older, accepted)
	if err == nil || !strings.Contains(err.Error(), "older than accepted generation") {
		t.Fatalf("BuildReconcilePlan(older) error = %v", err)
	}

	conflict := desired
	conflict.Slots = append([]DesiredSlot(nil), desired.Slots...)
	conflict.Slots[0] = cloneDesiredSlot(desired.Slots[0])
	conflict.Slots[0].Model = "gpt-5.6"
	_, err = BuildReconcilePlan(owner, conflict, accepted)
	if err == nil || !strings.Contains(err.Error(), "conflicts with the already accepted desired digest") {
		t.Fatalf("BuildReconcilePlan(conflict) error = %v", err)
	}

	invalidInitial := ObservedState{Slots: []ObservedSlot{{SlotID: "codex-0000", DesiredDigest: desiredDigest(t, desired.Slots[0]), Phase: ObservedRunning}}}
	_, err = BuildReconcilePlan(owner, desired, invalidInitial)
	if err == nil || !strings.Contains(err.Error(), "before a desired generation is accepted") {
		t.Fatalf("BuildReconcilePlan(unaccepted slots) error = %v", err)
	}
}

func TestReconcileDiagnosticsRedactDesiredStateAndPaths(t *testing.T) {
	owner := desiredTestOwner(t, 1)
	desired := desiredTestState(1)
	plan, err := BuildReconcilePlan(owner, desired, ObservedState{Slots: []ObservedSlot{}})
	if err != nil {
		t.Fatalf("BuildReconcilePlan() error = %v", err)
	}
	observed := acceptedObserved(t, desired, []ObservedSlot{{SlotID: "codex-0000", DesiredDigest: plan.Actions[0].DesiredDigest, Phase: ObservedPrepared}})
	output := fmt.Sprint(plan) + "\n" + fmt.Sprint(plan.Actions[0]) + "\n" + fmt.Sprint(observed) + "\n" + fmt.Sprint(observed.Slots[0])
	for _, forbidden := range []string{
		owner.Capacities[0].Root,
		desired.Slots[0].AgentID,
		desired.Slots[0].ConfigRevision,
		desired.Slots[0].Model,
		desired.Slots[0].Skills[0].ID,
		desired.Slots[0].MCPGrants[0].ID,
		desired.Slots[0].MemoryRefs[0].ID,
		plan.Actions[0].DesiredDigest,
	} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("redacted diagnostic contains %q: %s", forbidden, output)
		}
	}
	if !strings.Contains(output, "prepare=1") || !strings.Contains(output, "launcher=native") {
		t.Fatalf("redacted diagnostic lacks lifecycle summary: %s", output)
	}
}

func assertSingleAction(t *testing.T, plan ReconcilePlan, kind ActionKind, reason ActionReason) {
	t.Helper()
	if len(plan.Actions) != 1 || plan.Actions[0].Kind != kind || plan.Actions[0].Reason != reason {
		t.Fatalf("plan = %#v, want one %s/%s action", plan, kind, reason)
	}
}

func acceptedObserved(t *testing.T, desired DesiredState, slots []ObservedSlot) ObservedState {
	t.Helper()
	digest, err := desired.Digest()
	if err != nil {
		t.Fatalf("DesiredState.Digest() error = %v", err)
	}
	return ObservedState{AcceptedGeneration: desired.Generation, AcceptedDesiredDigest: digest, Slots: slots}
}
