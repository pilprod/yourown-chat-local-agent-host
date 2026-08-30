package managedbinding

import (
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
)

func TestRuntimeConfigBinderConstructsKagentClaudeOwnerABIWithoutPolicyArgv(t *testing.T) {
	policy, plan := nativePolicyAndPlanForTest()
	policy.Capacities[0].RuntimeContract = managedruntimecontract.KagentClaudeV1
	policy.Capacities[0].Native.RuntimeExecutable = "/opt/kagent/kagent-claude"
	policy.Capacities[0].Native.ProviderExecutable = "/opt/claude/claude"
	policy.Capacities[0].Native.FixedArgs = []string{}
	policy.Capacities[0].Native.HostFilesystemAccess = managedruntimepolicy.HostFilesystemAccessRead
	plan.Slots[0].Runtime = materialize.ProviderClaude

	binder, err := NewRuntimeConfigBinder(policy, plan)
	if err != nil {
		t.Fatal(err)
	}
	configs, err := binder(24)
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 || configs[0].Runtime != materialize.ProviderClaude ||
		configs[0].RuntimeContract != managedruntimecontract.KagentClaudeV1 ||
		configs[0].Native.Executable != "/opt/kagent/kagent-claude" ||
		configs[0].Native.ProviderExecutable != "/opt/claude/claude" || configs[0].Native.Arguments != nil {
		t.Fatalf("kagent Claude runtime config = %#v", configs)
	}
}
