package managed

import (
	"fmt"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

// ObservedPhase is the local persisted lifecycle state for one managed slot.
// A stopped/absent slot is represented by omitting it from ObservedState.
type ObservedPhase string

const (
	ObservedPrepared ObservedPhase = "prepared"
	ObservedStarting ObservedPhase = "starting"
	ObservedRunning  ObservedPhase = "running"
	ObservedStopping ObservedPhase = "stopping"
	ObservedFailed   ObservedPhase = "failed"
)

// ObservedState contains local, credential-free lifecycle observations. Slots
// must be sorted and unique so persistence and reconciliation have one
// canonical representation.
type ObservedState struct {
	AcceptedGeneration    uint64
	AcceptedDesiredDigest string
	Slots                 []ObservedSlot
}

type ObservedSlot struct {
	SlotID        string
	DesiredDigest string
	Phase         ObservedPhase
}

type ActionKind string

const (
	ActionStop    ActionKind = "stop"
	ActionPrepare ActionKind = "prepare"
	ActionStart   ActionKind = "start"
	ActionWait    ActionKind = "wait"
)

type ActionReason string

const (
	ReasonNotDesired     ActionReason = "not-desired"
	ReasonDesiredChanged ActionReason = "desired-changed"
	ReasonSlotAbsent     ActionReason = "slot-absent"
	ReasonPrepared       ActionReason = "prepared"
	ReasonTransitioning  ActionReason = "transitioning"
	ReasonFailed         ActionReason = "failed"
)

// ReconcileAction contains no local path, executable, command, environment,
// endpoint, or credential. Runtime and Launcher are copied from owner capacity,
// never from cluster desired state. Desired is populated only for prepare and
// start actions and is an immutable deep copy of validated cluster state.
type ReconcileAction struct {
	Kind                   ActionKind
	Reason                 ActionReason
	SlotID                 string
	CapacityID             string
	Runtime                materialize.Provider
	Launcher               runner.Mode
	SlotProfileID          string
	ExpectedObservedDigest string
	ExpectedObservedPhase  ObservedPhase
	DesiredDigest          string
	Desired                *DesiredSlot
}

type ReconcilePlan struct {
	DesiredGeneration  uint64
	DesiredStateDigest string
	Actions            []ReconcileAction
	Unchanged          int
}

// BuildReconcilePlan computes at most one next lifecycle action per local slot.
// Replacement is deliberately two-pass: a stale process is stopped before a
// new desired revision may be prepared, and preparation completes before start.
// A caller must durably accept DesiredGeneration and DesiredStateDigest before
// executing actions from a newer generation. The function performs no I/O and
// does not launch or stop a process.
func BuildReconcilePlan(owner Config, desired DesiredState, observed ObservedState) (ReconcilePlan, error) {
	local, err := BuildPlan(owner)
	if err != nil {
		return ReconcilePlan{}, err
	}
	if err := validateDesiredState(local, desired); err != nil {
		return ReconcilePlan{}, err
	}
	desiredStateDigest, err := desired.Digest()
	if err != nil {
		return ReconcilePlan{}, err
	}
	if err := validateObservedState(local, desired.Generation, desiredStateDigest, observed); err != nil {
		return ReconcilePlan{}, err
	}

	desiredBySlot := make(map[string]desiredWithDigest, len(desired.Slots))
	for _, slot := range desired.Slots {
		digest, err := slot.Digest()
		if err != nil {
			return ReconcilePlan{}, fmt.Errorf("digest managed desired-state slot %q: %w", slot.SlotID, err)
		}
		desiredBySlot[slot.SlotID] = desiredWithDigest{slot: slot, digest: digest}
	}
	observedBySlot := make(map[string]ObservedSlot, len(observed.Slots))
	for _, slot := range observed.Slots {
		observedBySlot[slot.SlotID] = slot
	}

	plan := ReconcilePlan{
		DesiredGeneration:  desired.Generation,
		DesiredStateDigest: desiredStateDigest,
		Actions:            make([]ReconcileAction, 0, len(local.Slots)),
	}
	for _, localSlot := range local.Slots {
		want, wanted := desiredBySlot[localSlot.ID]
		current, exists := observedBySlot[localSlot.ID]

		switch {
		case !wanted && !exists:
			continue
		case !wanted && current.Phase == ObservedStopping:
			plan.Actions = append(plan.Actions, newAction(localSlot, ActionWait, ReasonTransitioning, current, "", nil))
		case !wanted:
			plan.Actions = append(plan.Actions, newAction(localSlot, ActionStop, ReasonNotDesired, current, "", nil))
		case !exists:
			plan.Actions = append(plan.Actions, newAction(localSlot, ActionPrepare, ReasonSlotAbsent, ObservedSlot{}, want.digest, &want.slot))
		case current.DesiredDigest != want.digest && current.Phase == ObservedStopping:
			plan.Actions = append(plan.Actions, newAction(localSlot, ActionWait, ReasonDesiredChanged, current, want.digest, nil))
		case current.DesiredDigest != want.digest:
			plan.Actions = append(plan.Actions, newAction(localSlot, ActionStop, ReasonDesiredChanged, current, want.digest, nil))
		case current.Phase == ObservedPrepared:
			plan.Actions = append(plan.Actions, newAction(localSlot, ActionStart, ReasonPrepared, current, want.digest, &want.slot))
		case current.Phase == ObservedStarting || current.Phase == ObservedStopping:
			plan.Actions = append(plan.Actions, newAction(localSlot, ActionWait, ReasonTransitioning, current, want.digest, nil))
		case current.Phase == ObservedFailed:
			plan.Actions = append(plan.Actions, newAction(localSlot, ActionStop, ReasonFailed, current, want.digest, nil))
		case current.Phase == ObservedRunning:
			plan.Unchanged++
		}
	}
	return plan, nil
}

type desiredWithDigest struct {
	slot   DesiredSlot
	digest string
}

func validateObservedState(local Plan, desiredGeneration uint64, desiredStateDigest string, observed ObservedState) error {
	if observed.Slots == nil {
		return fmt.Errorf("managed observed-state slots must be an explicit array")
	}
	if observed.AcceptedGeneration == 0 {
		if observed.AcceptedDesiredDigest != "" {
			return fmt.Errorf("managed observed-state cannot have an accepted desired digest without an accepted generation")
		}
		if len(observed.Slots) != 0 {
			return fmt.Errorf("managed observed-state cannot contain slots before a desired generation is accepted")
		}
	} else {
		if !desiredDigestPattern.MatchString(observed.AcceptedDesiredDigest) {
			return fmt.Errorf("managed observed-state accepted desired digest is invalid")
		}
		if desiredGeneration < observed.AcceptedGeneration {
			return fmt.Errorf("managed desired-state generation %d is older than accepted generation %d", desiredGeneration, observed.AcceptedGeneration)
		}
		if desiredGeneration == observed.AcceptedGeneration && desiredStateDigest != observed.AcceptedDesiredDigest {
			return fmt.Errorf("managed desired-state generation %d conflicts with the already accepted desired digest", desiredGeneration)
		}
	}
	advertised := make(map[string]struct{}, len(local.Slots))
	for _, slot := range local.Slots {
		advertised[slot.ID] = struct{}{}
	}
	previousSlotID := ""
	for _, slot := range observed.Slots {
		if previousSlotID != "" && previousSlotID >= slot.SlotID {
			return fmt.Errorf("managed observed-state slots must be sorted and unique by slot ID")
		}
		previousSlotID = slot.SlotID
		if _, exists := advertised[slot.SlotID]; !exists {
			return fmt.Errorf("managed observed-state slot %q is not advertised by the owner profile", slot.SlotID)
		}
		if !desiredDigestPattern.MatchString(slot.DesiredDigest) {
			return fmt.Errorf("managed observed-state slot %q desired digest is invalid", slot.SlotID)
		}
		switch slot.Phase {
		case ObservedPrepared, ObservedStarting, ObservedRunning, ObservedStopping, ObservedFailed:
		default:
			return fmt.Errorf("managed observed-state slot %q phase %q is invalid", slot.SlotID, slot.Phase)
		}
	}
	return nil
}

func newAction(local Slot, kind ActionKind, reason ActionReason, observed ObservedSlot, desiredDigest string, desired *DesiredSlot) ReconcileAction {
	action := ReconcileAction{
		Kind:                   kind,
		Reason:                 reason,
		SlotID:                 local.ID,
		CapacityID:             local.CapacityID,
		Runtime:                local.Runtime,
		Launcher:               local.Launcher,
		SlotProfileID:          local.SlotProfileID,
		ExpectedObservedDigest: observed.DesiredDigest,
		ExpectedObservedPhase:  observed.Phase,
		DesiredDigest:          desiredDigest,
	}
	if desired != nil {
		clone := cloneDesiredSlot(*desired)
		action.Desired = &clone
	}
	return action
}

// RedactedDiagnostic omits desired contents, local paths, full revisions, and
// observed details. Slot/capacity IDs and owner-selected runtime/launcher are
// safe operational routing metadata.
func (action ReconcileAction) RedactedDiagnostic() string {
	return fmt.Sprintf("managed action=%s reason=%s slot=%s capacity=%s runtime=%s launcher=%s", action.Kind, action.Reason, action.SlotID, action.CapacityID, action.Runtime, action.Launcher)
}

func (action ReconcileAction) String() string { return action.RedactedDiagnostic() }

func (observed ObservedState) RedactedDiagnostic() string {
	counts := map[ObservedPhase]int{}
	for _, slot := range observed.Slots {
		counts[slot.Phase]++
	}
	return fmt.Sprintf("managed observed accepted_generation=%d slots=%d prepared=%d starting=%d running=%d stopping=%d failed=%d", observed.AcceptedGeneration, len(observed.Slots), counts[ObservedPrepared], counts[ObservedStarting], counts[ObservedRunning], counts[ObservedStopping], counts[ObservedFailed])
}

func (observed ObservedState) String() string { return observed.RedactedDiagnostic() }

func (slot ObservedSlot) RedactedDiagnostic() string {
	return fmt.Sprintf("managed observed slot=%s phase=%s", slot.SlotID, slot.Phase)
}

func (slot ObservedSlot) String() string { return slot.RedactedDiagnostic() }

func (plan ReconcilePlan) RedactedDiagnostic() string {
	counts := map[ActionKind]int{}
	for _, action := range plan.Actions {
		counts[action.Kind]++
	}
	return fmt.Sprintf("managed reconcile generation=%d actions=%d stop=%d prepare=%d start=%d wait=%d unchanged=%d", plan.DesiredGeneration, len(plan.Actions), counts[ActionStop], counts[ActionPrepare], counts[ActionStart], counts[ActionWait], plan.Unchanged)
}

func (plan ReconcilePlan) String() string { return plan.RedactedDiagnostic() }
