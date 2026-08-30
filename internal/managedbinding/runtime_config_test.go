package managedbinding

import (
	"reflect"
	"strings"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestRuntimeConfigBinderFreezesExactNativeOwnerPolicy(t *testing.T) {
	policy, plan := nativePolicyAndPlanForTest()
	binder, err := NewRuntimeConfigBinder(policy, plan)
	if err != nil {
		t.Fatal(err)
	}
	policy.Capacities[0].Image = "changed"
	policy.Capacities[0].ProviderHome = "/changed"
	policy.Capacities[0].Native.ProviderExecutable = "/changed"
	policy.Capacities[0].Native.FixedArgs[0] = "changed"
	plan.Slots[0].WorkspaceDirectory = "/changed"

	configs, err := binder(17)
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 {
		t.Fatalf("bound configs = %d", len(configs))
	}
	config := configs[0]
	wantPolicy, wantPlan := nativePolicyAndPlanForTest()
	bound, err := managedruntimepolicy.Bind(wantPolicy, wantPlan)
	if err != nil {
		t.Fatal(err)
	}
	slot := bound.Slots[0]
	if config.SlotID != slot.ID || config.Generation != 17 || config.Runtime != slot.Runtime || config.RuntimeContract != managedruntimecontract.ClientLocalV2 || config.Launcher != runner.ModeNative ||
		config.SlotDirectory != slot.SlotDirectory || config.Workspace != slot.WorkspaceDirectory || config.Native.Image != slot.Image ||
		config.Native.Executable != slot.Native.RuntimeExecutable || config.Native.ProviderExecutable != slot.Native.ProviderExecutable ||
		config.Native.ProviderHome != slot.ProviderHome || config.Native.ReadinessURL != slot.Native.ReadinessURL || config.Native.StopTimeout != slot.StopTimeout {
		t.Fatalf("native managed config changed owner policy: %#v", config)
	}
	wantArguments := []string{"managed", "runtime", "serve", "--listen", "127.0.0.1:18080"}
	if !reflect.DeepEqual(config.Native.Arguments, wantArguments) {
		t.Fatalf("native runtime arguments = %#v", config.Native.Arguments)
	}

	configs[0].Native.Arguments[0] = "changed"
	second, err := binder(18)
	if err != nil {
		t.Fatal(err)
	}
	if second[0].Generation != 18 || !reflect.DeepEqual(second[0].Native.Arguments, wantArguments) {
		t.Fatalf("reused binder aliased prior result: %#v", second[0])
	}
}

func TestRuntimeConfigBinderConstructsKagentCodexOwnerABIWithoutPolicyArgv(t *testing.T) {
	policy, plan := nativePolicyAndPlanForTest()
	policy.Capacities[0].RuntimeContract = managedruntimecontract.KagentCodexV1
	policy.Capacities[0].Native.RuntimeExecutable = "/opt/kagent/kagent-codex"
	policy.Capacities[0].Native.FixedArgs = []string{}
	policy.Capacities[0].Native.HostFilesystemAccess = managedruntimepolicy.HostFilesystemAccessRead
	binder, err := NewRuntimeConfigBinder(policy, plan)
	if err != nil {
		t.Fatal(err)
	}
	configs, err := binder(23)
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 || configs[0].RuntimeContract != managedruntimecontract.KagentCodexV1 ||
		configs[0].Native.Executable != "/opt/kagent/kagent-codex" || configs[0].Native.ProviderExecutable != "/opt/codex/codex" ||
		configs[0].Native.Arguments != nil {
		t.Fatalf("kagent Codex runtime config = %#v", configs)
	}
}

func TestRuntimeConfigBinderRejectsUnsupportedOrAmbiguousPolicy(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*managedruntimepolicy.Policy, *managed.Plan)
		needle string
	}{
		{name: "changed child command", mutate: func(policy *managedruntimepolicy.Policy, _ *managed.Plan) {
			policy.Capacities[0].Native.FixedArgs = []string{"serve"}
		}, needle: "fixed client-local child command"},
		{name: "missing native variant", mutate: func(policy *managedruntimepolicy.Policy, _ *managed.Plan) {
			policy.Capacities[0].Native = nil
		}, needle: "must contain only native launcher policy"},
		{name: "provider root overlaps managed root", mutate: func(policy *managedruntimepolicy.Policy, _ *managed.Plan) {
			policy.Capacities[0].ProviderHome = "/private/managed"
		}, needle: "providerHome must not overlap"},
		{name: "docker", mutate: func(policy *managedruntimepolicy.Policy, plan *managed.Plan) {
			policy.Capacities[0].Launcher = runner.ModeDocker
			policy.Capacities[0].Native = nil
			policy.Capacities[0].Docker = &managedruntimepolicy.Docker{DockerExecutable: "/usr/local/bin/docker", Network: "bridge"}
			plan.Slots[0].Launcher = runner.ModeDocker
		}, needle: "Docker runtime policy is not available"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policy, plan := nativePolicyAndPlanForTest()
			test.mutate(&policy, &plan)
			if _, err := NewRuntimeConfigBinder(policy, plan); err == nil || !strings.Contains(err.Error(), test.needle) {
				t.Fatalf("NewRuntimeConfigBinder() error = %v", err)
			}
		})
	}

	policy, plan := nativePolicyAndPlanForTest()
	binder, err := NewRuntimeConfigBinder(policy, plan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := binder(0); err == nil || !strings.Contains(err.Error(), "generation") {
		t.Fatalf("zero-generation binder error = %v", err)
	}
}

func nativePolicyAndPlanForTest() (managedruntimepolicy.Policy, managed.Plan) {
	policy := managedruntimepolicy.Policy{Version: managedruntimepolicy.VersionV1, Capacities: []managedruntimepolicy.Capacity{{
		ID: "codex", Launcher: runner.ModeNative,
		Image: "registry.example/runtime@sha256:" + strings.Repeat("a", 64), ProviderHome: "/private/provider/codex",
		StopTimeoutSeconds: 45,
		Native: &managedruntimepolicy.Native{
			RuntimeExecutable: "/opt/yourown-chat/client-local", ProviderExecutable: "/opt/codex/codex",
			FixedArgs: []string{"managed", "runtime", "serve"}, ReadinessPortBase: 18080,
		},
	}}}
	plan := managed.Plan{Capacities: 1, Slots: []managed.Slot{{
		ID: "codex-0000", CapacityID: "codex", Ordinal: 0, Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative,
		SlotProfileID: "codex-native", SlotDirectory: "/private/managed/slots/codex-0000",
		WorkspaceDirectory: "/private/managed/workspaces/codex-0000",
	}}}
	return policy, plan
}
