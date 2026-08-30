package managedbinding

import (
	"fmt"
	"slices"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntime"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

// NewRuntimeConfigBinder authoritatively binds and freezes one owner policy to
// its exact advertised plan, then returns the post-Broker-Ready generation
// adapter used by NewFactory. It deliberately does not accept an exported
// BoundPlan: callers cannot bypass cross-slot path and auth-home isolation by
// mutating an earlier projection. The v1 production adapter intentionally
// supports native slots only; Docker remains fail-closed until its owner-pinned
// workspace and provider authentication mounts are part of the contract.
func NewRuntimeConfigBinder(policy managedruntimepolicy.Policy, plan managed.Plan) (ConfigBinder, error) {
	bound, err := managedruntimepolicy.Bind(policy, plan)
	if err != nil {
		return nil, fmt.Errorf("bind managed runtime owner policy: %w", err)
	}
	if len(bound.Slots) == 0 {
		return nil, fmt.Errorf("managed runtime bound plan has no slots")
	}
	slots := make([]managedruntimepolicy.BoundSlot, len(bound.Slots))
	for index, slot := range bound.Slots {
		if slot.Launcher == runner.ModeDocker {
			return nil, fmt.Errorf("managed Docker runtime policy is not available until provider and workspace mounts are bound")
		}
		if slot.Launcher != runner.ModeNative || slot.Native == nil || slot.Docker != nil {
			return nil, fmt.Errorf("managed native runtime policy variant is incomplete")
		}
		switch slot.RuntimeContract {
		case managedruntimecontract.ClientLocalV2:
			if !isNativeRuntimeChildCommand(slot.Native.FixedArgs) {
				return nil, fmt.Errorf("managed native runtime executable must use the fixed client-local child command")
			}
		case managedruntimecontract.KagentCodexV1, managedruntimecontract.KagentClaudeV1:
			want := materialize.ProviderCodex
			if slot.RuntimeContract == managedruntimecontract.KagentClaudeV1 {
				want = materialize.ProviderClaude
			}
			if slot.Runtime != want || len(slot.Native.FixedArgs) != 0 {
				return nil, fmt.Errorf("managed kagent external runtime contract is incomplete")
			}
		default:
			return nil, fmt.Errorf("managed native runtime contract is unsupported")
		}
		cloned := slot
		cloned.Native = &managedruntimepolicy.BoundNative{
			RuntimeExecutable:    slot.Native.RuntimeExecutable,
			ProviderExecutable:   slot.Native.ProviderExecutable,
			FixedArgs:            slices.Clone(slot.Native.FixedArgs),
			ListenAddress:        slot.Native.ListenAddress,
			ReadinessURL:         slot.Native.ReadinessURL,
			HostFilesystemAccess: slot.Native.HostFilesystemAccess,
		}
		slots[index] = cloned
	}

	return func(generation uint64) ([]managedruntime.Config, error) {
		if generation == 0 {
			return nil, fmt.Errorf("managed runtime Broker generation must be greater than zero")
		}
		configs := make([]managedruntime.Config, len(slots))
		for index, slot := range slots {
			var arguments []string
			if slot.RuntimeContract == managedruntimecontract.ClientLocalV2 {
				arguments = append(slices.Clone(slot.Native.FixedArgs), "--listen", slot.Native.ListenAddress)
			}
			configs[index] = managedruntime.Config{
				SlotID: slot.ID, Generation: generation, Runtime: slot.Runtime, RuntimeContract: slot.RuntimeContract, Launcher: slot.Launcher,
				SlotDirectory: slot.SlotDirectory, Workspace: slot.WorkspaceDirectory,
				Native: managedruntime.NativeConfig{
					Image: slot.Image, Executable: slot.Native.RuntimeExecutable,
					ProviderExecutable: slot.Native.ProviderExecutable, ProviderHome: slot.ProviderHome,
					Arguments: arguments, ReadinessURL: slot.Native.ReadinessURL, StopTimeout: slot.StopTimeout,
					HostFilesystemAccess: slot.Native.HostFilesystemAccess,
				},
			}
		}
		return configs, nil
	}, nil
}

func isNativeRuntimeChildCommand(arguments []string) bool {
	return len(arguments) == 3 && arguments[0] == "managed" && arguments[1] == "runtime" && arguments[2] == "serve"
}
