package managed

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

const (
	// DesiredStateVersionV1 is the first transport-neutral managed runtime
	// domain contract. It is not a substitute for the Substrate wire protocol.
	DesiredStateVersionV1 = "v1"

	maxDesiredReferences = 128
	maxLogicalIDBytes    = 253
	maxModelBytes        = 256
	maxEffortBytes       = 32
)

var (
	logicalIDPattern     = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]{0,251}[a-z0-9])?$`)
	revisionIDPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	mcpGrantIDPattern    = regexp.MustCompile(`^mcp-[0-9a-f]{64}$`)
	effortPattern        = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	mcpToolNamePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	desiredDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// DesiredState is cluster-owned desired state for the slots selected by a
// Substrate assignment. Empty reference lists are explicit: nil is rejected.
// Runtime, launcher, filesystem paths, commands, environment, endpoints, and
// credentials are deliberately absent and therefore cannot override local
// owner policy.
type DesiredState struct {
	Version    string        `json:"version"`
	Generation uint64        `json:"generation"`
	Slots      []DesiredSlot `json:"slots"`
}

// DesiredSlot binds one immutable cluster assignment to one advertised local
// slot. ConfigRevision identifies the complete cluster-owned agent config;
// Skills and MemoryRefs identify immutable inputs, while MCPGrants contain
// only logical grant IDs and explicit tool allowlists.
type DesiredSlot struct {
	SlotID         string            `json:"slotId"`
	AssignmentID   string            `json:"assignmentId"`
	AgentID        string            `json:"agentId"`
	ConfigRevision string            `json:"configRevision"`
	Model          string            `json:"model"`
	Effort         string            `json:"effort"`
	Skills         []RevisionedRef   `json:"skills"`
	MCPGrants      []LogicalMCPGrant `json:"mcpGrants"`
	MemoryRefs     []RevisionedRef   `json:"memoryRefs"`
}

// RevisionedRef names one immutable cluster-owned skill or memory input.
// Revision is the lowercase SHA-256 identity after cluster-side resolution;
// mutable source URLs and local paths never cross this domain boundary.
type RevisionedRef struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
}

// LogicalMCPGrant cannot carry an upstream URL or bearer capability. Those are
// resolved and delivered separately by the authenticated host-local relay.
type LogicalMCPGrant struct {
	ID    string   `json:"id"`
	Tools []string `json:"tools"`
}

// ValidateDesiredState validates cluster desired state against owner-advertised
// capacity without touching the filesystem or probing a runtime.
func ValidateDesiredState(owner Config, desired DesiredState) error {
	local, err := BuildPlan(owner)
	if err != nil {
		return err
	}
	return validateDesiredState(local, desired)
}

func validateDesiredState(local Plan, desired DesiredState) error {
	if err := validateDesiredStateShape(desired); err != nil {
		return err
	}
	if len(desired.Slots) > len(local.Slots) {
		return fmt.Errorf("managed desired-state selects %d slots but owner capacity advertises %d", len(desired.Slots), len(local.Slots))
	}

	advertised := make(map[string]Slot, len(local.Slots))
	for _, slot := range local.Slots {
		advertised[slot.ID] = slot
	}
	for _, slot := range desired.Slots {
		if _, exists := advertised[slot.SlotID]; !exists {
			return fmt.Errorf("managed desired-state slot %q is not advertised by the owner profile", slot.SlotID)
		}
	}
	return nil
}

func validateDesiredStateShape(desired DesiredState) error {
	if desired.Version != DesiredStateVersionV1 {
		return fmt.Errorf("managed desired-state version must be %q", DesiredStateVersionV1)
	}
	if desired.Generation == 0 {
		return fmt.Errorf("managed desired-state generation must be greater than zero")
	}
	if desired.Slots == nil {
		return fmt.Errorf("managed desired-state slots must be an explicit array")
	}
	if len(desired.Slots) > maxSingleRegistrationSlots {
		return fmt.Errorf("managed desired-state contains more than %d slots", maxSingleRegistrationSlots)
	}
	previousSlotID := ""
	assignments := make(map[string]string, len(desired.Slots))
	for index := range desired.Slots {
		slot := desired.Slots[index]
		if previousSlotID != "" && previousSlotID >= slot.SlotID {
			return fmt.Errorf("managed desired-state slots must be sorted and unique by slot ID")
		}
		previousSlotID = slot.SlotID
		if previousSlot, duplicate := assignments[slot.AssignmentID]; duplicate {
			return fmt.Errorf("managed desired-state assignment %q is bound to both %q and %q", slot.AssignmentID, previousSlot, slot.SlotID)
		}
		assignments[slot.AssignmentID] = slot.SlotID
		if err := validateDesiredSlot(slot); err != nil {
			return fmt.Errorf("managed desired-state slot %q: %w", slot.SlotID, err)
		}
	}
	return nil
}

// Digest returns the versioned identity of one complete accepted cluster
// desired generation. Persisting it with Generation prevents replay and
// same-generation equivocation after reconnect.
func (desired DesiredState) Digest() (string, error) {
	if err := validateDesiredStateShape(desired); err != nil {
		return "", err
	}
	canonical, err := json.Marshal(desired)
	if err != nil {
		return "", fmt.Errorf("encode managed desired-state: %w", err)
	}
	digest := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func validateDesiredSlot(slot DesiredSlot) error {
	if err := validateLogicalID(slot.SlotID, "slot ID"); err != nil {
		return err
	}
	if err := validateLogicalID(slot.AssignmentID, "assignment ID"); err != nil {
		return err
	}
	if err := validateLogicalID(slot.AgentID, "agent ID"); err != nil {
		return err
	}
	if !revisionIDPattern.MatchString(slot.ConfigRevision) {
		return fmt.Errorf("config revision must be 64 lowercase hexadecimal characters")
	}
	if err := validatePortableIdentifier(slot.Model, maxModelBytes, "model"); err != nil {
		return err
	}
	if len(slot.Effort) > maxEffortBytes || !effortPattern.MatchString(slot.Effort) {
		return fmt.Errorf("effort must be a lowercase runtime capability name between 1 and %d bytes", maxEffortBytes)
	}
	if slot.Skills == nil {
		return fmt.Errorf("skills must be an explicit array")
	}
	if slot.MCPGrants == nil {
		return fmt.Errorf("MCP grants must be an explicit array")
	}
	if slot.MemoryRefs == nil {
		return fmt.Errorf("memory refs must be an explicit array")
	}
	if err := validateRevisionedRefs(slot.Skills, "skills"); err != nil {
		return err
	}
	if err := validateMCPGrants(slot.MCPGrants); err != nil {
		return err
	}
	if err := validateRevisionedRefs(slot.MemoryRefs, "memory refs"); err != nil {
		return err
	}
	return nil
}

func validateRevisionedRefs(refs []RevisionedRef, label string) error {
	if len(refs) > maxDesiredReferences {
		return fmt.Errorf("%s contain more than %d references", label, maxDesiredReferences)
	}
	previousID := ""
	for _, ref := range refs {
		if err := validateLogicalID(ref.ID, label+" ID"); err != nil {
			return err
		}
		if previousID != "" && previousID >= ref.ID {
			return fmt.Errorf("%s must be sorted and unique by ID", label)
		}
		previousID = ref.ID
		if !revisionIDPattern.MatchString(ref.Revision) {
			return fmt.Errorf("%s revision must be 64 lowercase hexadecimal characters", label)
		}
	}
	return nil
}

func validateMCPGrants(grants []LogicalMCPGrant) error {
	if len(grants) > maxDesiredReferences {
		return fmt.Errorf("MCP grants contain more than %d references", maxDesiredReferences)
	}
	previousID := ""
	for _, grant := range grants {
		if !mcpGrantIDPattern.MatchString(grant.ID) {
			return fmt.Errorf("MCP grant ID must be mcp- followed by 64 lowercase hexadecimal characters")
		}
		if previousID != "" && previousID >= grant.ID {
			return fmt.Errorf("MCP grants must be sorted and unique by ID")
		}
		previousID = grant.ID
		if len(grant.Tools) == 0 {
			return fmt.Errorf("MCP grant %q requires an explicit tool allowlist", grant.ID)
		}
		previousTool := ""
		for _, tool := range grant.Tools {
			if !mcpToolNamePattern.MatchString(tool) {
				return fmt.Errorf("MCP grant %q tool name is invalid", grant.ID)
			}
			if previousTool != "" && previousTool >= tool {
				return fmt.Errorf("MCP grant %q tools must be sorted and unique", grant.ID)
			}
			previousTool = tool
		}
	}
	return nil
}

func validateLogicalID(value, label string) error {
	if len(value) > maxLogicalIDBytes || !logicalIDPattern.MatchString(value) {
		return fmt.Errorf("%s must be a lowercase logical ID between 1 and %d bytes", label, maxLogicalIDBytes)
	}
	return nil
}

func validatePortableIdentifier(value string, maximum int, label string) error {
	if value == "" || len(value) > maximum {
		return fmt.Errorf("%s must be between 1 and %d bytes", label, maximum)
	}
	if strings.IndexFunc(value, func(character rune) bool {
		return unicode.IsControl(character) || unicode.IsSpace(character)
	}) >= 0 {
		return fmt.Errorf("%s must not contain control or whitespace characters", label)
	}
	return nil
}

// Digest returns the exact desired-slot identity used to fence observed local
// state. The caller must validate the containing DesiredState first.
func (slot DesiredSlot) Digest() (string, error) {
	if err := validateDesiredSlot(slot); err != nil {
		return "", err
	}
	canonical, err := json.Marshal(struct {
		Version string      `json:"version"`
		Slot    DesiredSlot `json:"slot"`
	}{Version: DesiredStateVersionV1, Slot: slot})
	if err != nil {
		return "", fmt.Errorf("encode managed desired slot: %w", err)
	}
	digest := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

// RedactedDiagnostic exposes counts and lifecycle identity only. It omits
// agent, model, effort, config revision, reference IDs, and tool names.
func (desired DesiredState) RedactedDiagnostic() string {
	skills, grants, memories := 0, 0, 0
	for _, slot := range desired.Slots {
		skills += len(slot.Skills)
		grants += len(slot.MCPGrants)
		memories += len(slot.MemoryRefs)
	}
	return fmt.Sprintf("managed desired-state generation=%d slots=%d skills=%d mcp_grants=%d memory_refs=%d", desired.Generation, len(desired.Slots), skills, grants, memories)
}

func (desired DesiredState) String() string { return desired.RedactedDiagnostic() }

func (slot DesiredSlot) RedactedDiagnostic() string {
	return fmt.Sprintf("managed desired slot=%s skills=%d mcp_grants=%d memory_refs=%d", slot.SlotID, len(slot.Skills), len(slot.MCPGrants), len(slot.MemoryRefs))
}

func (slot DesiredSlot) String() string { return slot.RedactedDiagnostic() }

func cloneDesiredSlot(slot DesiredSlot) DesiredSlot {
	clone := slot
	clone.Skills = append([]RevisionedRef(nil), slot.Skills...)
	clone.MemoryRefs = append([]RevisionedRef(nil), slot.MemoryRefs...)
	clone.MCPGrants = make([]LogicalMCPGrant, len(slot.MCPGrants))
	for index, grant := range slot.MCPGrants {
		clone.MCPGrants[index] = grant
		clone.MCPGrants[index].Tools = append([]string(nil), grant.Tools...)
	}
	return clone
}
