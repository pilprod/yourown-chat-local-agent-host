package managedbinding

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestRuntimeConfigBinderFreezesExactNativeOwnerPolicy(t *testing.T) {
	bound := nativeBoundPlanForTest()
	binder, err := NewRuntimeConfigBinder(bound)
	if err != nil {
		t.Fatal(err)
	}
	bound.Slots[0].Image = "changed"
	bound.Slots[0].ProviderHome = "/changed"
	bound.Slots[0].Native.ProviderExecutable = "/changed"
	bound.Slots[0].Native.FixedArgs[0] = "changed"

	configs, err := binder(17)
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 {
		t.Fatalf("bound configs = %d", len(configs))
	}
	config := configs[0]
	slot := nativeBoundPlanForTest().Slots[0]
	if config.SlotID != slot.ID || config.Generation != 17 || config.Runtime != slot.Runtime || config.Launcher != runner.ModeNative ||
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

func TestRuntimeConfigBinderRejectsUnsupportedOrAmbiguousPolicy(t *testing.T) {
	tests := []struct {
		name   string
		bound  managedruntimepolicy.BoundPlan
		needle string
	}{
		{name: "empty", bound: managedruntimepolicy.BoundPlan{}, needle: "no slots"},
		{name: "changed child command", bound: func() managedruntimepolicy.BoundPlan {
			bound := nativeBoundPlanForTest()
			bound.Slots[0].Native.FixedArgs = []string{"serve"}
			return bound
		}(), needle: "fixed client-local child command"},
		{name: "missing native variant", bound: func() managedruntimepolicy.BoundPlan {
			bound := nativeBoundPlanForTest()
			bound.Slots[0].Native = nil
			return bound
		}(), needle: "native runtime policy variant is incomplete"},
		{name: "docker", bound: managedruntimepolicy.BoundPlan{Slots: []managedruntimepolicy.BoundSlot{{
			ID: "claude-0000", Runtime: materialize.ProviderClaude, Launcher: runner.ModeDocker,
			Docker: &managedruntimepolicy.BoundDocker{DockerExecutable: "/usr/local/bin/docker", Network: "bridge"},
		}}}, needle: "Docker runtime policy is not available"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := NewRuntimeConfigBinder(test.bound); err == nil || !strings.Contains(err.Error(), test.needle) {
				t.Fatalf("NewRuntimeConfigBinder() error = %v", err)
			}
		})
	}

	binder, err := NewRuntimeConfigBinder(nativeBoundPlanForTest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := binder(0); err == nil || !strings.Contains(err.Error(), "generation") {
		t.Fatalf("zero-generation binder error = %v", err)
	}
}

func nativeBoundPlanForTest() managedruntimepolicy.BoundPlan {
	return managedruntimepolicy.BoundPlan{Slots: []managedruntimepolicy.BoundSlot{{
		ID: "codex-0000", CapacityID: "codex", Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative,
		SlotDirectory: "/private/managed/slots/codex-0000", WorkspaceDirectory: "/private/managed/workspaces/codex-0000",
		ProviderHome: "/private/provider/codex/codex-0000", Image: "registry.example/runtime@sha256:" + strings.Repeat("a", 64),
		StopTimeout: 45 * time.Second,
		Native: &managedruntimepolicy.BoundNative{
			RuntimeExecutable: "/opt/yourown-chat/client-local", ProviderExecutable: "/opt/codex/codex",
			FixedArgs: []string{"managed", "runtime", "serve"}, ListenAddress: "127.0.0.1:18080",
			ReadinessURL: "http://127.0.0.1:18080/readyz",
		},
	}}}
}
