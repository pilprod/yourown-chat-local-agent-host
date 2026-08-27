package managed

import (
	"fmt"
	"regexp"
	"slices"
)

const SlotCapabilityPolicyVersionV1 uint32 = 1

const maxSlotPolicyProfiles = 64

var slotPolicyDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// SlotCapabilityPolicy is the minimal transport-independent projection of the
// server-issued external-provider policy needed by client-local. Sandbox,
// labels, and compute capacity remain server authority and are intentionally
// absent: the client only selects issued profile IDs and echoes the policy
// digest during Connect.
type SlotCapabilityPolicy struct {
	Version  uint32                  `json:"version"`
	Digest   string                  `json:"digest"`
	Profiles []SlotCapabilityProfile `json:"profiles"`
}

// SlotCapabilityProfile grants a bounded number of slots under one opaque,
// server-issued profile identity.
type SlotCapabilityProfile struct {
	ID       string `json:"id"`
	MaxSlots uint32 `json:"maxSlots"`
}

// Clone returns a defensively owned policy projection. Callers cannot mutate
// registration or session authority through the returned profile slice.
func (policy SlotCapabilityPolicy) Clone() SlotCapabilityPolicy {
	policy.Profiles = slices.Clone(policy.Profiles)
	return policy
}

// Equal reports exact equality of two already-projected server policies. The
// digest remains part of the comparison: a session response cannot silently
// replace the policy persisted at enrollment even if its visible profiles
// happen to look the same.
func (policy SlotCapabilityPolicy) Equal(other SlotCapabilityPolicy) bool {
	return policy.Version == other.Version &&
		policy.Digest == other.Digest &&
		slices.Equal(policy.Profiles, other.Profiles)
}

// ValidateSlotCapabilityPolicy checks a server policy projection without
// binding it to a local capacity plan.
func ValidateSlotCapabilityPolicy(policy SlotCapabilityPolicy) error {
	_, err := validateSlotCapabilityPolicy(policy)
	return err
}

// ConnectAdvertisement is the complete non-secret slot claim which a future
// Substrate transport adapter may encode into ConnectHello. There are no
// client-owned sandbox, label, or capacity fields to spoof.
type ConnectAdvertisement struct {
	PolicyDigest string
	Slots        []AdvertisedSlot
}

type AdvertisedSlot struct {
	SlotID        string
	SlotProfileID string
}

// BindPlanToSlotPolicy proves that every owner-advertised slot references an
// issued profile and that aggregate use stays within each profile's bound.
// It performs no I/O and does not reinterpret runtime or launcher policy.
func BindPlanToSlotPolicy(plan Plan, policy SlotCapabilityPolicy) (ConnectAdvertisement, error) {
	profiles, err := validateSlotCapabilityPolicy(policy)
	if err != nil {
		return ConnectAdvertisement{}, err
	}
	if len(plan.Slots) == 0 || len(plan.Slots) > maxSingleRegistrationSlots {
		return ConnectAdvertisement{}, fmt.Errorf("managed slot plan must contain between 1 and %d slots", maxSingleRegistrationSlots)
	}

	counts := make(map[string]uint32, len(profiles))
	advertisement := ConnectAdvertisement{
		PolicyDigest: policy.Digest,
		Slots:        make([]AdvertisedSlot, len(plan.Slots)),
	}
	previousSlotID := ""
	for index, slot := range plan.Slots {
		if err := validateLogicalID(slot.ID, "slot ID"); err != nil {
			return ConnectAdvertisement{}, fmt.Errorf("managed slot plan: %w", err)
		}
		if previousSlotID != "" && previousSlotID >= slot.ID {
			return ConnectAdvertisement{}, fmt.Errorf("managed slot plan slots must be sorted and unique by slot ID")
		}
		previousSlotID = slot.ID
		if !slotProfileIDPattern.MatchString(slot.SlotProfileID) || len(slot.SlotProfileID) > maxSlotProfileIDBytes {
			return ConnectAdvertisement{}, fmt.Errorf("managed slot %q has an invalid slot profile ID", slot.ID)
		}
		maximum, issued := profiles[slot.SlotProfileID]
		if !issued {
			return ConnectAdvertisement{}, fmt.Errorf("managed slot %q selects slot profile %q which is not issued by the registration", slot.ID, slot.SlotProfileID)
		}
		counts[slot.SlotProfileID]++
		if counts[slot.SlotProfileID] > maximum {
			return ConnectAdvertisement{}, fmt.Errorf("managed slot profile %q selects %d slots but the registration grants at most %d", slot.SlotProfileID, counts[slot.SlotProfileID], maximum)
		}
		advertisement.Slots[index] = AdvertisedSlot{SlotID: slot.ID, SlotProfileID: slot.SlotProfileID}
	}
	return advertisement, nil
}

func validateSlotCapabilityPolicy(policy SlotCapabilityPolicy) (map[string]uint32, error) {
	if policy.Version != SlotCapabilityPolicyVersionV1 {
		return nil, fmt.Errorf("managed slot capability policy version must be %d", SlotCapabilityPolicyVersionV1)
	}
	if !slotPolicyDigestPattern.MatchString(policy.Digest) {
		return nil, fmt.Errorf("managed slot capability policy digest must be 64 lowercase hexadecimal characters")
	}
	if len(policy.Profiles) == 0 || len(policy.Profiles) > maxSlotPolicyProfiles {
		return nil, fmt.Errorf("managed slot capability policy must contain between 1 and %d profiles", maxSlotPolicyProfiles)
	}
	profiles := make(map[string]uint32, len(policy.Profiles))
	previousID := ""
	for _, profile := range policy.Profiles {
		if len(profile.ID) > maxSlotProfileIDBytes || !slotProfileIDPattern.MatchString(profile.ID) {
			return nil, fmt.Errorf("managed slot capability policy contains an invalid profile ID")
		}
		if previousID != "" && previousID >= profile.ID {
			return nil, fmt.Errorf("managed slot capability policy profiles must be sorted and unique by ID")
		}
		previousID = profile.ID
		if profile.MaxSlots == 0 || profile.MaxSlots > maxSingleRegistrationSlots {
			return nil, fmt.Errorf("managed slot capability profile %q max slots must be between 1 and %d", profile.ID, maxSingleRegistrationSlots)
		}
		profiles[profile.ID] = profile.MaxSlots
	}
	return profiles, nil
}
