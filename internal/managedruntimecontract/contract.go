// Package managedruntimecontract identifies the locally selected runtime ABI
// behind one managed ExternalSlot. The value is owner policy: it is never read
// from a cluster WorkloadSpec.
package managedruntimecontract

import "fmt"

// Contract selects the exact config and process ABI for a managed runtime.
type Contract string

const (
	// ClientLocalV2 preserves the existing client-local child runtime and its
	// portable {version:"v2",runtime,...} activation config.
	ClientLocalV2 Contract = "client-local-v2"
	// KagentCodexV1 selects the native kagent-codex external-host process ABI.
	// Its cluster input is the portable canonical v2 revision; the adapter
	// translates that input to private runtime settings after the owner has
	// selected executable paths, argv, provider home, and credentials.
	KagentCodexV1 Contract = "kagent-codex-v1"
	// KagentClaudeV1 selects the native kagent-claude external-host ABI. It
	// consumes the placement-neutral portable v2 config emitted by the shared
	// coding-agent compiler; executable, argv, paths, and credentials remain
	// local owner policy.
	KagentClaudeV1 Contract = "kagent-claude-v1"
)

// Normalize keeps pre-extension runtime-policy v1 documents compatible by
// treating an omitted contract as the legacy client-local v2 ABI.
func Normalize(contract Contract) (Contract, error) {
	if contract == "" {
		return ClientLocalV2, nil
	}
	switch contract {
	case ClientLocalV2, KagentCodexV1, KagentClaudeV1:
		return contract, nil
	default:
		return "", fmt.Errorf("managed runtime contract %q is unsupported", contract)
	}
}

// IsKagentExternal reports contracts that use domain-separated launch tokens,
// mutual private-transport authentication, and owner-constructed argv.
func IsKagentExternal(contract Contract) bool {
	return contract == KagentCodexV1 || contract == KagentClaudeV1
}
