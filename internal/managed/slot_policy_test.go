package managed

import (
	"strings"
	"testing"
)

func TestBindPlanToSlotPolicyBuildsProfileOnlyAdvertisement(t *testing.T) {
	owner := desiredTestOwner(t, 2)
	plan, err := BuildPlan(owner)
	if err != nil {
		t.Fatal(err)
	}
	policy := slotPolicyForTest("codex-native", 2)

	advertisement, err := BindPlanToSlotPolicy(plan, policy)
	if err != nil {
		t.Fatalf("BindPlanToSlotPolicy() error = %v", err)
	}
	if advertisement.PolicyDigest != policy.Digest || len(advertisement.Slots) != 2 {
		t.Fatalf("advertisement = %#v", advertisement)
	}
	for index, slot := range advertisement.Slots {
		if slot.SlotID != plan.Slots[index].ID || slot.SlotProfileID != "codex-native" {
			t.Fatalf("advertisement slot[%d] = %#v", index, slot)
		}
	}
}

func TestBindPlanToSlotPolicyRejectsUnissuedAndOvercommittedProfiles(t *testing.T) {
	owner := desiredTestOwner(t, 2)
	plan, err := BuildPlan(owner)
	if err != nil {
		t.Fatal(err)
	}

	_, err = BindPlanToSlotPolicy(plan, slotPolicyForTest("other-profile", 2))
	if err == nil || !strings.Contains(err.Error(), "not issued") {
		t.Fatalf("unissued profile error = %v", err)
	}
	_, err = BindPlanToSlotPolicy(plan, slotPolicyForTest("codex-native", 1))
	if err == nil || !strings.Contains(err.Error(), "grants at most 1") {
		t.Fatalf("overcommitted profile error = %v", err)
	}
}

func TestBindPlanToSlotPolicyRejectsMalformedServerProjection(t *testing.T) {
	owner := desiredTestOwner(t, 1)
	plan, err := BuildPlan(owner)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		mutate func(*SlotCapabilityPolicy)
		want   string
	}{
		{name: "version", mutate: func(policy *SlotCapabilityPolicy) { policy.Version = 2 }, want: "version"},
		{name: "digest", mutate: func(policy *SlotCapabilityPolicy) { policy.Digest = "SHA256:bad" }, want: "digest"},
		{name: "no profiles", mutate: func(policy *SlotCapabilityPolicy) { policy.Profiles = nil }, want: "between 1"},
		{name: "unsorted", mutate: func(policy *SlotCapabilityPolicy) {
			policy.Profiles = []SlotCapabilityProfile{{ID: "zulu", MaxSlots: 1}, {ID: "alpha", MaxSlots: 1}}
		}, want: "sorted and unique"},
		{name: "duplicate", mutate: func(policy *SlotCapabilityPolicy) {
			policy.Profiles = append(policy.Profiles, policy.Profiles[0])
		}, want: "sorted and unique"},
		{name: "invalid ID", mutate: func(policy *SlotCapabilityPolicy) { policy.Profiles[0].ID = "-bad" }, want: "invalid profile ID"},
		{name: "zero bound", mutate: func(policy *SlotCapabilityPolicy) { policy.Profiles[0].MaxSlots = 0 }, want: "max slots"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policy := slotPolicyForTest("codex-native", 1)
			test.mutate(&policy)
			_, err := BindPlanToSlotPolicy(plan, policy)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("BindPlanToSlotPolicy() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestBindPlanToSlotPolicyRejectsForgedPlanProfile(t *testing.T) {
	owner := desiredTestOwner(t, 1)
	plan, err := BuildPlan(owner)
	if err != nil {
		t.Fatal(err)
	}
	plan.Slots[0].SlotProfileID = "-forged"
	_, err = BindPlanToSlotPolicy(plan, slotPolicyForTest("codex-native", 1))
	if err == nil || !strings.Contains(err.Error(), "invalid slot profile ID") {
		t.Fatalf("forged plan error = %v", err)
	}
}

func slotPolicyForTest(profileID string, maxSlots uint32) SlotCapabilityPolicy {
	return SlotCapabilityPolicy{
		Version: SlotCapabilityPolicyVersionV1,
		Digest:  strings.Repeat("a", 64),
		Profiles: []SlotCapabilityProfile{{
			ID:       profileID,
			MaxSlots: maxSlots,
		}},
	}
}
