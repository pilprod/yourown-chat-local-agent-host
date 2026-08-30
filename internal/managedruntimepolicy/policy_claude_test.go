package managedruntimepolicy

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestDecodeAndBindKagentClaudeOwnerContract(t *testing.T) {
	root := t.TempDir()
	document := policyDocument{
		Version: VersionV1,
		Capacities: []capacityDocument{{
			ID: "claude", Launcher: "native", RuntimeContract: string(managedruntimecontract.KagentClaudeV1),
			Image: testNativeImage, ProviderHome: filepath.Join(root, "provider-homes", "claude"), StopTimeoutSeconds: 45,
			Native: &nativeDocument{
				RuntimeExecutable: "/opt/kagent/kagent-claude", ProviderExecutable: "/opt/claude/claude",
				FixedArgs: []string{}, ReadinessPortBase: 19080, HostFilesystemAccess: HostFilesystemAccessRead,
			},
		}},
	}
	policy := decodeDocument(t, document)
	plan, err := managed.BuildPlan(managed.Config{
		Version: managed.ConfigVersionV3,
		Capacities: []managed.Capacity{{
			ID: "claude", Runtime: materialize.ProviderClaude, Launcher: runner.ModeNative,
			SlotProfileID: "claude-native", Slots: 1, Root: filepath.Join(root, "managed"),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	bound, err := Bind(policy, plan)
	if err != nil {
		t.Fatalf("Bind() error = %v", err)
	}
	if len(bound.Slots) != 1 || bound.Slots[0].RuntimeContract != managedruntimecontract.KagentClaudeV1 ||
		bound.Slots[0].Runtime != materialize.ProviderClaude || bound.Slots[0].Native == nil ||
		bound.Slots[0].Native.RuntimeExecutable != "/opt/kagent/kagent-claude" ||
		bound.Slots[0].Native.ProviderExecutable != "/opt/claude/claude" || len(bound.Slots[0].Native.FixedArgs) != 0 {
		t.Fatalf("kagent Claude owner contract = %#v", bound.Slots)
	}

	plan.Slots[0].Runtime = materialize.ProviderCodex
	if _, err := Bind(policy, plan); err == nil || !strings.Contains(err.Error(), "non-Claude") {
		t.Fatalf("Bind(non-Claude) error = %v", err)
	}
}
