// Package managedruntimepolicy owns the private, node-local launcher policy
// for managed client-local capacities. Cluster desired state cannot select an
// executable, image, network, path, or launcher through this package.
package managedruntimepolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

const (
	VersionV1                 = "v1"
	HostFilesystemAccessRead  = "host-read"
	maxPolicyBytes            = 1 << 20
	maxJSONDepth              = 32
	maxCapacities             = 128
	maxBoundSlots             = 256
	maxFixedArguments         = 128
	maxFixedArgumentBytes     = 16 << 10
	maxImageBytes             = 1024
	minimumReadinessPort      = 1024
	maximumStopTimeoutSeconds = 300
	readinessPath             = "/readyz"
)

var (
	capacityIDPattern  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,56}[a-z0-9])?$`)
	pinnedImagePattern = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)
	imageNamePattern   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._:/-]*[a-z0-9])?$`)
)

type boundCapacityState struct {
	root        string
	nextOrdinal int
	seen        bool
}

// Policy is one explicitly selected owner policy. Its exported fields support
// inspection and tests, but Bind revalidates the complete value so a caller
// cannot mutate a decoded policy and bypass its authority boundary.
type Policy struct {
	Version    string
	Capacities []Capacity
}

// Capacity contains common launcher policy, one owner-selected runtime ABI,
// and exactly one launcher variant. ProviderHome is a base path; Bind derives
// a private home per slot so scaled replicas never share authentication state.
type Capacity struct {
	ID                 string
	Launcher           runner.Mode
	RuntimeContract    managedruntimecontract.Contract
	Image              string
	ProviderHome       string
	StopTimeoutSeconds uint32
	Native             *Native
	Docker             *Docker
}

// Native is the complete executable allowlist for a native capacity.
type Native struct {
	RuntimeExecutable  string
	ProviderExecutable string
	FixedArgs          []string
	ReadinessPortBase  uint16
	// HostFilesystemAccess is an explicit local-owner opt-in to the native
	// adapter's host-readable baseline. Kagent external native activation fails
	// closed when it is empty, whether or not the Revision selects skills.
	HostFilesystemAccess string
}

// Docker is the complete local Docker authority for a container capacity.
// Only the isolated default bridge network is supported by v1.
type Docker struct {
	DockerExecutable string
	Network          string
}

// BoundPlan is a transport-neutral expansion of Policy over managed.Plan.
// Generation and cluster activation data are intentionally absent.
type BoundPlan struct {
	Slots []BoundSlot
}

// BoundSlot contains only local owner policy plus the already planned private
// slot/workspace paths. A later lifecycle adapter can construct its runtime
// Config without accepting paths, images, or executables from the cluster.
type BoundSlot struct {
	ID                 string
	CapacityID         string
	Ordinal            int
	Runtime            materialize.Provider
	RuntimeContract    managedruntimecontract.Contract
	Launcher           runner.Mode
	SlotProfileID      string
	SlotDirectory      string
	WorkspaceDirectory string
	ProviderHome       string
	Image              string
	StopTimeout        time.Duration
	Native             *BoundNative
	Docker             *BoundDocker
}

// BoundNative contains the exact local executable selection and derived
// loopback endpoint for one native slot.
type BoundNative struct {
	RuntimeExecutable    string
	ProviderExecutable   string
	FixedArgs            []string
	ListenAddress        string
	ReadinessURL         string
	HostFilesystemAccess string
}

// BoundDocker retains a single-element exact image allowlist in addition to
// the selected owner image on BoundSlot. A later adapter must not replace it
// with an image supplied by desired state.
type BoundDocker struct {
	DockerExecutable string
	Network          string
	AllowedImages    []string
}

// Load reads exactly one stable, owner-only policy file. It does not inspect
// or create provider homes, capacity roots, slot directories, or workspaces.
func Load(policyPath string) (Policy, error) {
	raw, err := readStableOwnerFile(policyPath, "managed runtime policy", maxPolicyBytes)
	if err != nil {
		return Policy{}, err
	}
	return Decode(raw)
}

// Decode validates one strict in-memory policy document.
func Decode(raw []byte) (Policy, error) {
	if len(raw) > maxPolicyBytes {
		return Policy{}, fmt.Errorf("managed runtime policy exceeds %d bytes", maxPolicyBytes)
	}
	if !utf8.Valid(raw) {
		return Policy{}, fmt.Errorf("managed runtime policy is not valid UTF-8")
	}
	if err := rejectInvalidUnicodeEscapes(raw); err != nil {
		return Policy{}, fmt.Errorf("managed runtime policy contains invalid Unicode: %w", err)
	}
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return Policy{}, fmt.Errorf("managed runtime policy contains invalid JSON: %w", err)
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return Policy{}, fmt.Errorf("decode managed runtime policy: %w", err)
	}
	if err := requireExactKeys(top, "version", "capacities"); err != nil {
		return Policy{}, fmt.Errorf("managed runtime policy %w", err)
	}

	var version string
	if err := json.Unmarshal(top["version"], &version); err != nil || version != VersionV1 {
		return Policy{}, fmt.Errorf("managed runtime policy version must be %q", VersionV1)
	}
	var rawCapacities []json.RawMessage
	if err := json.Unmarshal(top["capacities"], &rawCapacities); err != nil || rawCapacities == nil {
		return Policy{}, fmt.Errorf("managed runtime policy capacities must be an array")
	}

	policy := Policy{Version: version, Capacities: make([]Capacity, len(rawCapacities))}
	for index, rawCapacity := range rawCapacities {
		capacity, err := decodeCapacity(rawCapacity)
		if err != nil {
			return Policy{}, fmt.Errorf("managed runtime policy capacity %d: %w", index, err)
		}
		policy.Capacities[index] = capacity
	}
	if err := validatePolicy(policy); err != nil {
		return Policy{}, err
	}
	return clonePolicy(policy), nil
}

func decodeCapacity(raw json.RawMessage) (Capacity, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return Capacity{}, fmt.Errorf("must be an object")
	}
	for _, key := range []string{"id", "launcher", "image", "providerHome", "stopTimeoutSeconds"} {
		if _, exists := object[key]; !exists {
			return Capacity{}, fmt.Errorf("field %q is required", key)
		}
	}
	var launcher runner.Mode
	if err := json.Unmarshal(object["launcher"], &launcher); err != nil {
		return Capacity{}, fmt.Errorf("launcher must be a string")
	}

	wantVariant := ""
	switch launcher {
	case runner.ModeNative:
		wantVariant = "native"
	case runner.ModeDocker:
		wantVariant = "docker"
	default:
		return Capacity{}, fmt.Errorf("launcher must be %q or %q", runner.ModeNative, runner.ModeDocker)
	}
	if err := requireExactKeysWithOptional(object,
		[]string{"id", "launcher", "image", "providerHome", "stopTimeoutSeconds", wantVariant},
		[]string{"runtimeContract"},
	); err != nil {
		return Capacity{}, err
	}

	capacity := Capacity{Launcher: launcher}
	if err := decodeRequired(object, "id", &capacity.ID); err != nil {
		return Capacity{}, err
	}
	if err := decodeRequired(object, "image", &capacity.Image); err != nil {
		return Capacity{}, err
	}
	if err := decodeRequired(object, "providerHome", &capacity.ProviderHome); err != nil {
		return Capacity{}, err
	}
	if err := decodeRequired(object, "stopTimeoutSeconds", &capacity.StopTimeoutSeconds); err != nil {
		return Capacity{}, err
	}
	if rawContract, exists := object["runtimeContract"]; exists {
		if err := json.Unmarshal(rawContract, &capacity.RuntimeContract); err != nil {
			return Capacity{}, fmt.Errorf("field %q has an invalid value", "runtimeContract")
		}
	}
	normalizedContract, err := managedruntimecontract.Normalize(capacity.RuntimeContract)
	if err != nil {
		return Capacity{}, err
	}
	capacity.RuntimeContract = normalizedContract

	switch launcher {
	case runner.ModeNative:
		native, err := decodeNative(object["native"])
		if err != nil {
			return Capacity{}, err
		}
		capacity.Native = &native
	case runner.ModeDocker:
		docker, err := decodeDocker(object["docker"])
		if err != nil {
			return Capacity{}, err
		}
		capacity.Docker = &docker
	}
	return capacity, nil
}

func decodeNative(raw json.RawMessage) (Native, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return Native{}, fmt.Errorf("native must be an object")
	}
	if err := requireExactKeysWithOptional(object,
		[]string{"runtimeExecutable", "providerExecutable", "fixedArgs", "readinessPortBase"},
		[]string{"hostFilesystemAccess"},
	); err != nil {
		return Native{}, fmt.Errorf("native %w", err)
	}
	var native Native
	for _, field := range []struct {
		key   string
		value any
	}{
		{key: "runtimeExecutable", value: &native.RuntimeExecutable},
		{key: "providerExecutable", value: &native.ProviderExecutable},
		{key: "fixedArgs", value: &native.FixedArgs},
		{key: "readinessPortBase", value: &native.ReadinessPortBase},
	} {
		if err := decodeRequired(object, field.key, field.value); err != nil {
			return Native{}, err
		}
	}
	if rawAccess, exists := object["hostFilesystemAccess"]; exists {
		if err := json.Unmarshal(rawAccess, &native.HostFilesystemAccess); err != nil {
			return Native{}, fmt.Errorf("field %q has an invalid value", "hostFilesystemAccess")
		}
	}
	if native.FixedArgs == nil {
		return Native{}, fmt.Errorf("native fixedArgs must be an array")
	}
	return native, nil
}

func decodeDocker(raw json.RawMessage) (Docker, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return Docker{}, fmt.Errorf("docker must be an object")
	}
	if err := requireExactKeys(object, "dockerExecutable", "network"); err != nil {
		return Docker{}, fmt.Errorf("docker %w", err)
	}
	var docker Docker
	if err := decodeRequired(object, "dockerExecutable", &docker.DockerExecutable); err != nil {
		return Docker{}, err
	}
	if err := decodeRequired(object, "network", &docker.Network); err != nil {
		return Docker{}, err
	}
	return docker, nil
}

func decodeRequired(object map[string]json.RawMessage, key string, target any) error {
	if err := json.Unmarshal(object[key], target); err != nil {
		return fmt.Errorf("field %q has an invalid value", key)
	}
	return nil
}

// Bind proves exact capacity/launcher correspondence and expands only owner
// values. It performs no filesystem I/O.
func Bind(policy Policy, plan managed.Plan) (BoundPlan, error) {
	if err := validatePolicy(policy); err != nil {
		return BoundPlan{}, err
	}
	if plan.Capacities < 1 || len(plan.Slots) == 0 || len(plan.Slots) > maxBoundSlots {
		return BoundPlan{}, fmt.Errorf("managed runtime policy requires a managed plan with between 1 and %d slots", maxBoundSlots)
	}

	policies := make(map[string]Capacity, len(policy.Capacities))
	for _, capacity := range policy.Capacities {
		policies[capacity.ID] = capacity
	}
	states := make(map[string]*boundCapacityState, len(policy.Capacities))
	usedPorts := make(map[uint16]string)
	bound := BoundPlan{Slots: make([]BoundSlot, 0, len(plan.Slots))}
	previousCapacity := ""

	for _, slot := range plan.Slots {
		capacity, exists := policies[slot.CapacityID]
		if !exists {
			return BoundPlan{}, fmt.Errorf("managed plan capacity %q has no runtime policy", slot.CapacityID)
		}
		if previousCapacity != "" && slot.CapacityID < previousCapacity {
			return BoundPlan{}, fmt.Errorf("managed plan slots must be ordered by capacity ID and ordinal")
		}
		previousCapacity = slot.CapacityID
		if slot.Launcher != capacity.Launcher {
			return BoundPlan{}, fmt.Errorf("managed plan capacity %q launcher %q does not match owner runtime policy %q", slot.CapacityID, slot.Launcher, capacity.Launcher)
		}
		if slot.Runtime != materialize.ProviderCodex && slot.Runtime != materialize.ProviderClaude {
			return BoundPlan{}, fmt.Errorf("managed plan slot %q has an unsupported runtime", slot.ID)
		}
		if slot.Ordinal < 0 || slot.ID != fmt.Sprintf("%s-%04d", slot.CapacityID, slot.Ordinal) {
			return BoundPlan{}, fmt.Errorf("managed plan slot %q does not match capacity and ordinal", slot.ID)
		}

		state := states[slot.CapacityID]
		if state == nil {
			state = &boundCapacityState{}
			states[slot.CapacityID] = state
		}
		if slot.Ordinal != state.nextOrdinal {
			return BoundPlan{}, fmt.Errorf("managed plan capacity %q ordinals must be contiguous from zero", slot.CapacityID)
		}
		state.nextOrdinal++
		state.seen = true

		root, err := validatePlanPaths(slot)
		if err != nil {
			return BoundPlan{}, err
		}
		if state.root == "" {
			state.root = root
		} else if state.root != root {
			return BoundPlan{}, fmt.Errorf("managed plan capacity %q uses multiple roots", slot.CapacityID)
		}

		contract, err := managedruntimecontract.Normalize(capacity.RuntimeContract)
		if err != nil {
			return BoundPlan{}, err
		}
		if contract == managedruntimecontract.KagentCodexV1 && slot.Runtime != materialize.ProviderCodex {
			return BoundPlan{}, fmt.Errorf("managed plan capacity %q selects the kagent Codex contract for a non-Codex runtime", capacity.ID)
		}
		if contract == managedruntimecontract.KagentClaudeV1 && slot.Runtime != materialize.ProviderClaude {
			return BoundPlan{}, fmt.Errorf("managed plan capacity %q selects the kagent Claude contract for a non-Claude runtime", capacity.ID)
		}
		boundSlot := BoundSlot{
			ID: slot.ID, CapacityID: slot.CapacityID, Ordinal: slot.Ordinal,
			Runtime: slot.Runtime, RuntimeContract: contract, Launcher: capacity.Launcher, SlotProfileID: slot.SlotProfileID,
			SlotDirectory: slot.SlotDirectory, WorkspaceDirectory: slot.WorkspaceDirectory,
			ProviderHome: filepath.Join(capacity.ProviderHome, slot.ID),
			Image:        capacity.Image, StopTimeout: time.Duration(capacity.StopTimeoutSeconds) * time.Second,
		}
		switch capacity.Launcher {
		case runner.ModeNative:
			portValue := int(capacity.Native.ReadinessPortBase) + slot.Ordinal
			if portValue > 65535 {
				return BoundPlan{}, fmt.Errorf("managed runtime policy capacity %q readiness ports exceed 65535", capacity.ID)
			}
			port := uint16(portValue)
			if owner, duplicate := usedPorts[port]; duplicate {
				return BoundPlan{}, fmt.Errorf("managed runtime policy capacities %q and %q select the same readiness port %d", owner, capacity.ID, port)
			}
			usedPorts[port] = capacity.ID
			listen := net.JoinHostPort("127.0.0.1", fmt.Sprintf("%d", port))
			boundSlot.Native = &BoundNative{
				RuntimeExecutable:    capacity.Native.RuntimeExecutable,
				ProviderExecutable:   capacity.Native.ProviderExecutable,
				FixedArgs:            slices.Clone(capacity.Native.FixedArgs),
				ListenAddress:        listen,
				ReadinessURL:         (&url.URL{Scheme: "http", Host: listen, Path: readinessPath}).String(),
				HostFilesystemAccess: capacity.Native.HostFilesystemAccess,
			}
		case runner.ModeDocker:
			boundSlot.Docker = &BoundDocker{
				DockerExecutable: capacity.Docker.DockerExecutable,
				Network:          capacity.Docker.Network,
				AllowedImages:    []string{capacity.Image},
			}
		}
		bound.Slots = append(bound.Slots, boundSlot)
	}

	if plan.Capacities != len(states) || len(states) != len(policy.Capacities) {
		return BoundPlan{}, fmt.Errorf("managed runtime policy and plan must contain exactly the same capacities")
	}
	for _, capacity := range policy.Capacities {
		if state := states[capacity.ID]; state == nil || !state.seen {
			return BoundPlan{}, fmt.Errorf("managed runtime policy capacity %q is missing from the plan", capacity.ID)
		}
	}
	if err := validateBoundRoots(policy.Capacities, states); err != nil {
		return BoundPlan{}, err
	}
	return bound, nil
}

func validatePolicy(policy Policy) error {
	if policy.Version != VersionV1 {
		return fmt.Errorf("managed runtime policy version must be %q", VersionV1)
	}
	if len(policy.Capacities) == 0 || len(policy.Capacities) > maxCapacities {
		return fmt.Errorf("managed runtime policy must contain between 1 and %d capacities", maxCapacities)
	}
	previousID := ""
	for _, capacity := range policy.Capacities {
		if !capacityIDPattern.MatchString(capacity.ID) {
			return fmt.Errorf("managed runtime policy capacity ID must be a lowercase DNS label no longer than 58 characters")
		}
		if previousID != "" && capacity.ID <= previousID {
			return fmt.Errorf("managed runtime policy capacities must have sorted unique IDs")
		}
		previousID = capacity.ID
		if capacity.Launcher != runner.ModeNative && capacity.Launcher != runner.ModeDocker {
			return fmt.Errorf("managed runtime policy capacity %q launcher must be %q or %q", capacity.ID, runner.ModeNative, runner.ModeDocker)
		}
		if err := validatePinnedImage(capacity.Image, capacity.ID); err != nil {
			return err
		}
		if err := validateAbsolutePath(capacity.ProviderHome, "providerHome", capacity.ID); err != nil {
			return err
		}
		if capacity.StopTimeoutSeconds < 1 || capacity.StopTimeoutSeconds > maximumStopTimeoutSeconds {
			return fmt.Errorf("managed runtime policy capacity %q stopTimeoutSeconds must be between 1 and %d", capacity.ID, maximumStopTimeoutSeconds)
		}

		contract, err := managedruntimecontract.Normalize(capacity.RuntimeContract)
		if err != nil {
			return fmt.Errorf("managed runtime policy capacity %q: %w", capacity.ID, err)
		}
		if managedruntimecontract.IsKagentExternal(contract) && capacity.Launcher != runner.ModeNative {
			return fmt.Errorf("managed runtime policy capacity %q kagent external contract requires the native launcher", capacity.ID)
		}

		switch capacity.Launcher {
		case runner.ModeNative:
			if capacity.Native == nil || capacity.Docker != nil {
				return fmt.Errorf("managed runtime policy capacity %q must contain only native launcher policy", capacity.ID)
			}
			if err := validateNative(capacity.ID, contract, *capacity.Native); err != nil {
				return err
			}
		case runner.ModeDocker:
			if capacity.Docker == nil || capacity.Native != nil {
				return fmt.Errorf("managed runtime policy capacity %q must contain only docker launcher policy", capacity.ID)
			}
			if err := validateDocker(capacity.ID, *capacity.Docker); err != nil {
				return err
			}
		}
	}
	for left := 0; left < len(policy.Capacities); left++ {
		for right := left + 1; right < len(policy.Capacities); right++ {
			leftHome := policy.Capacities[left].ProviderHome
			rightHome := policy.Capacities[right].ProviderHome
			if pathsOverlap(leftHome, rightHome) {
				return fmt.Errorf("managed runtime policy providerHome roots must be non-overlapping")
			}
		}
	}
	return nil
}

func validateNative(capacityID string, contract managedruntimecontract.Contract, native Native) error {
	if err := validateAbsolutePath(native.RuntimeExecutable, "native.runtimeExecutable", capacityID); err != nil {
		return err
	}
	if err := validateAbsolutePath(native.ProviderExecutable, "native.providerExecutable", capacityID); err != nil {
		return err
	}
	if native.FixedArgs == nil {
		return fmt.Errorf("managed runtime policy capacity %q native.fixedArgs must be an array", capacityID)
	}
	if len(native.FixedArgs) > maxFixedArguments {
		return fmt.Errorf("managed runtime policy capacity %q native.fixedArgs contains more than %d arguments", capacityID, maxFixedArguments)
	}
	for _, argument := range native.FixedArgs {
		if !utf8.ValidString(argument) || strings.ContainsRune(argument, '\x00') || len(argument) > maxFixedArgumentBytes {
			return fmt.Errorf("managed runtime policy capacity %q native.fixedArgs contains an invalid argument", capacityID)
		}
	}
	if managedruntimecontract.IsKagentExternal(contract) && len(native.FixedArgs) != 0 {
		return fmt.Errorf("managed runtime policy capacity %q kagent external native.fixedArgs must be empty", capacityID)
	}
	if native.HostFilesystemAccess != "" && native.HostFilesystemAccess != HostFilesystemAccessRead {
		return fmt.Errorf("managed runtime policy capacity %q native.hostFilesystemAccess must be empty or %q", capacityID, HostFilesystemAccessRead)
	}
	if managedruntimecontract.IsKagentExternal(contract) && native.HostFilesystemAccess != HostFilesystemAccessRead {
		return fmt.Errorf("managed runtime policy capacity %q kagent external native.hostFilesystemAccess must be %q", capacityID, HostFilesystemAccessRead)
	}
	if !managedruntimecontract.IsKagentExternal(contract) && native.HostFilesystemAccess != "" {
		return fmt.Errorf("managed runtime policy capacity %q native.hostFilesystemAccess is supported only by kagent external runtimes", capacityID)
	}
	if native.ReadinessPortBase < minimumReadinessPort {
		return fmt.Errorf("managed runtime policy capacity %q native.readinessPortBase must be between %d and 65535", capacityID, minimumReadinessPort)
	}
	return nil
}

func validateDocker(capacityID string, docker Docker) error {
	if err := validateAbsolutePath(docker.DockerExecutable, "docker.dockerExecutable", capacityID); err != nil {
		return err
	}
	if docker.Network != "bridge" {
		return fmt.Errorf("managed runtime policy capacity %q docker.network must be %q", capacityID, "bridge")
	}
	return nil
}

func validatePinnedImage(image, capacityID string) error {
	if len(image) == 0 || len(image) > maxImageBytes || !pinnedImagePattern.MatchString(image) || strings.Contains(image, "://") {
		return fmt.Errorf("managed runtime policy capacity %q image must be an exact sha256 digest-pinned image reference", capacityID)
	}
	name := image[:strings.LastIndex(image, "@")]
	if !imageNamePattern.MatchString(name) || filepath.Clean(name) != name || strings.Contains(name, "\\") || strings.Contains(name, "//") || strings.Contains(name, "..") {
		return fmt.Errorf("managed runtime policy capacity %q image must be an exact sha256 digest-pinned image reference", capacityID)
	}
	return nil
}

func validateAbsolutePath(value, field, capacityID string) error {
	if strings.TrimSpace(value) == "" || !filepath.IsAbs(value) || filepath.Clean(value) != value || value == string(filepath.Separator) || strings.ContainsRune(value, '\x00') {
		return fmt.Errorf("managed runtime policy capacity %q %s must be an absolute normalized non-root path", capacityID, field)
	}
	return nil
}

func validatePlanPaths(slot managed.Slot) (string, error) {
	for _, path := range []struct{ value, label string }{
		{value: slot.SlotDirectory, label: "slot directory"},
		{value: slot.WorkspaceDirectory, label: "workspace directory"},
	} {
		if strings.TrimSpace(path.value) == "" || !filepath.IsAbs(path.value) || filepath.Clean(path.value) != path.value || path.value == string(filepath.Separator) || strings.ContainsRune(path.value, '\x00') {
			return "", fmt.Errorf("managed plan slot %q %s must be an absolute normalized non-root path", slot.ID, path.label)
		}
	}
	root := filepath.Dir(filepath.Dir(slot.SlotDirectory))
	if root == string(filepath.Separator) || slot.SlotDirectory != filepath.Join(root, "slots", slot.ID) || slot.WorkspaceDirectory != filepath.Join(root, "workspaces", slot.ID) {
		return "", fmt.Errorf("managed plan slot %q paths do not match its capacity root", slot.ID)
	}
	return root, nil
}

func validateBoundRoots(capacities []Capacity, states map[string]*boundCapacityState) error {
	roots := make([]string, 0, len(states))
	for _, capacity := range capacities {
		state := states[capacity.ID]
		if state == nil || state.root == "" {
			return fmt.Errorf("managed runtime policy capacity %q is missing a capacity root", capacity.ID)
		}
		alreadyKnown := false
		for _, root := range roots {
			if root == state.root {
				alreadyKnown = true
				break
			}
			if pathsOverlap(root, state.root) {
				return fmt.Errorf("managed plan capacity roots must be equal or non-overlapping")
			}
		}
		if !alreadyKnown {
			roots = append(roots, state.root)
		}
	}
	for _, capacity := range capacities {
		for _, root := range roots {
			if pathsOverlap(capacity.ProviderHome, root) {
				return fmt.Errorf("managed runtime policy capacity %q providerHome must not overlap a managed capacity root", capacity.ID)
			}
		}
	}
	for _, capacity := range capacities {
		executables := []string{}
		if capacity.Native != nil {
			executables = append(executables, capacity.Native.RuntimeExecutable, capacity.Native.ProviderExecutable)
		}
		if capacity.Docker != nil {
			executables = append(executables, capacity.Docker.DockerExecutable)
		}
		for _, executable := range executables {
			for _, root := range roots {
				if root == executable || pathContains(root, executable) {
					return fmt.Errorf("managed runtime policy capacity %q executable must be outside every agent-writable managed and provider boundary", capacity.ID)
				}
			}
			for _, provider := range capacities {
				if provider.ProviderHome == executable || pathContains(provider.ProviderHome, executable) {
					return fmt.Errorf("managed runtime policy capacity %q executable must be outside every agent-writable managed and provider boundary", capacity.ID)
				}
			}
		}
	}
	return nil
}

// MarshalJSON fails closed so private paths, executables, and fixed arguments
// cannot enter generic JSON logs. Use the explicit v1 input document to persist
// owner policy.
func (Policy) MarshalJSON() ([]byte, error) {
	return nil, errors.New("managed runtime policy JSON serialization is disabled")
}
func (Capacity) MarshalJSON() ([]byte, error) {
	return nil, errors.New("managed runtime capacity JSON serialization is disabled")
}
func (Native) MarshalJSON() ([]byte, error) {
	return nil, errors.New("managed runtime native policy JSON serialization is disabled")
}
func (Docker) MarshalJSON() ([]byte, error) {
	return nil, errors.New("managed runtime docker policy JSON serialization is disabled")
}
func (BoundPlan) MarshalJSON() ([]byte, error) {
	return nil, errors.New("bound managed runtime plan JSON serialization is disabled")
}
func (BoundSlot) MarshalJSON() ([]byte, error) {
	return nil, errors.New("bound managed runtime slot JSON serialization is disabled")
}
func (BoundNative) MarshalJSON() ([]byte, error) {
	return nil, errors.New("bound managed native policy JSON serialization is disabled")
}
func (BoundDocker) MarshalJSON() ([]byte, error) {
	return nil, errors.New("bound managed docker policy JSON serialization is disabled")
}

func (Policy) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed runtime policy [redacted]")
}
func (Capacity) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed runtime capacity [redacted]")
}
func (Native) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed runtime native policy [redacted]")
}
func (Docker) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed runtime docker policy [redacted]")
}
func (BoundPlan) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "bound managed runtime plan [redacted]")
}
func (BoundSlot) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "bound managed runtime slot [redacted]")
}
func (BoundNative) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "bound managed native policy [redacted]")
}
func (BoundDocker) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "bound managed docker policy [redacted]")
}

func clonePolicy(policy Policy) Policy {
	cloned := Policy{Version: policy.Version, Capacities: make([]Capacity, len(policy.Capacities))}
	for index, capacity := range policy.Capacities {
		cloned.Capacities[index] = capacity
		if capacity.Native != nil {
			native := *capacity.Native
			native.FixedArgs = slices.Clone(capacity.Native.FixedArgs)
			cloned.Capacities[index].Native = &native
		}
		if capacity.Docker != nil {
			docker := *capacity.Docker
			cloned.Capacities[index].Docker = &docker
		}
	}
	return cloned
}

func pathsOverlap(left, right string) bool {
	return left == right || pathContains(left, right) || pathContains(right, left)
}

func pathContains(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	if err != nil || relative == "." || filepath.IsAbs(relative) {
		return false
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func requireExactKeys(object map[string]json.RawMessage, keys ...string) error {
	if len(object) != len(keys) {
		return fmt.Errorf("must contain exactly the documented fields")
	}
	for _, key := range keys {
		if _, exists := object[key]; !exists {
			return fmt.Errorf("field %q is required", key)
		}
	}
	return nil
}

func requireExactKeysWithOptional(object map[string]json.RawMessage, required, optional []string) error {
	allowed := make(map[string]struct{}, len(required)+len(optional))
	for _, key := range required {
		allowed[key] = struct{}{}
		if _, exists := object[key]; !exists {
			return fmt.Errorf("field %q is required", key)
		}
	}
	for _, key := range optional {
		allowed[key] = struct{}{}
	}
	for key := range object {
		if _, exists := allowed[key]; !exists {
			return fmt.Errorf("must contain exactly the documented fields")
		}
	}
	return nil
}

func readStableOwnerFile(filePath, label string, maxBytes int64) ([]byte, error) {
	if strings.TrimSpace(filePath) == "" || !filepath.IsAbs(filePath) || filepath.Clean(filePath) != filePath {
		return nil, fmt.Errorf("%s path must be absolute and normalized", label)
	}
	linkInfo, err := os.Lstat(filePath)
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", label, err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s must not be a symbolic link", label)
	}
	resolved, err := filepath.EvalSymlinks(filePath)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", label, err)
	}
	file, err := os.Open(resolved)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", label, err)
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect opened %s: %w", label, err)
	}
	pathInfo, err := os.Lstat(resolved)
	if err != nil || pathInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(openedInfo, pathInfo) {
		return nil, fmt.Errorf("%s changed while it was opened", label)
	}
	if !openedInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", label)
	}
	if openedInfo.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must be owner-only", label)
	}
	if err := validateOwnerFileParents(filepath.Dir(resolved), label); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", label, err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", label, maxBytes)
	}
	afterRead, err := file.Stat()
	if err != nil || openedInfo.Size() != afterRead.Size() || !openedInfo.ModTime().Equal(afterRead.ModTime()) {
		return nil, fmt.Errorf("%s changed while it was read", label)
	}
	pathAfterRead, err := os.Lstat(resolved)
	if err != nil || pathAfterRead.Mode()&os.ModeSymlink != 0 || !os.SameFile(openedInfo, pathAfterRead) || openedInfo.Mode() != pathAfterRead.Mode() || openedInfo.Size() != pathAfterRead.Size() || !openedInfo.ModTime().Equal(pathAfterRead.ModTime()) {
		return nil, fmt.Errorf("%s path changed while it was read", label)
	}
	return raw, nil
}

func validateOwnerFileParents(directory, label string) error {
	for current := filepath.Clean(directory); ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err != nil {
			return fmt.Errorf("inspect %s parent: %w", label, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("%s parent must be a directory", label)
		}
		if info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("%s parent must not be writable by group or other users", label)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
	}
}

func rejectDuplicateJSONKeys(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := validateUniqueJSONValue(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("multiple JSON values")
		}
		return err
	}
	return nil
}

func validateUniqueJSONValue(decoder *json.Decoder, depth int) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	if depth >= maxJSONDepth {
		return fmt.Errorf("JSON nesting exceeds the supported limit")
	}
	switch delimiter {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return fmt.Errorf("JSON object key is not a string")
			}
			if _, duplicate := seen[key]; duplicate {
				return fmt.Errorf("duplicate JSON object key %q", key)
			}
			seen[key] = struct{}{}
			if err := validateUniqueJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim('}') {
			return fmt.Errorf("invalid JSON object")
		}
	case '[':
		for decoder.More() {
			if err := validateUniqueJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim(']') {
			return fmt.Errorf("invalid JSON array")
		}
	default:
		return fmt.Errorf("unexpected JSON delimiter")
	}
	return nil
}

func rejectInvalidUnicodeEscapes(raw []byte) error {
	for index := 0; index < len(raw); index++ {
		if raw[index] != '"' {
			continue
		}
		index++
		for index < len(raw) && raw[index] != '"' {
			if raw[index] != '\\' {
				index++
				continue
			}
			index++
			if index >= len(raw) {
				return fmt.Errorf("unterminated JSON escape")
			}
			if raw[index] != 'u' {
				index++
				continue
			}
			value, next, err := decodeUnicodeEscape(raw, index)
			if err != nil {
				return err
			}
			if value >= 0xd800 && value <= 0xdbff {
				if next+1 >= len(raw) || raw[next] != '\\' || raw[next+1] != 'u' {
					return fmt.Errorf("high surrogate is not followed by a low surrogate")
				}
				low, afterLow, err := decodeUnicodeEscape(raw, next+1)
				if err != nil {
					return err
				}
				if low < 0xdc00 || low > 0xdfff {
					return fmt.Errorf("high surrogate is not followed by a low surrogate")
				}
				index = afterLow
				continue
			}
			if value >= 0xdc00 && value <= 0xdfff {
				return fmt.Errorf("low surrogate is missing a preceding high surrogate")
			}
			index = next
		}
	}
	return nil
}

func decodeUnicodeEscape(raw []byte, uIndex int) (uint16, int, error) {
	if uIndex+4 >= len(raw) || raw[uIndex] != 'u' {
		return 0, 0, fmt.Errorf("truncated Unicode escape")
	}
	var value uint16
	for _, encoded := range raw[uIndex+1 : uIndex+5] {
		value <<= 4
		switch {
		case encoded >= '0' && encoded <= '9':
			value |= uint16(encoded - '0')
		case encoded >= 'a' && encoded <= 'f':
			value |= uint16(encoded-'a') + 10
		case encoded >= 'A' && encoded <= 'F':
			value |= uint16(encoded-'A') + 10
		default:
			return 0, 0, fmt.Errorf("invalid Unicode escape")
		}
	}
	return value, uIndex + 5, nil
}
