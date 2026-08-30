package managedbinding

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedherder"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntime"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/substrateclient"
)

type fakeController struct {
	mu         sync.Mutex
	drainCalls int
	drainErr   error
}

func (*fakeController) Start(context.Context, managedherder.Activation) error       { return nil }
func (*fakeController) Stop(context.Context, managedherder.Activation) error        { return nil }
func (*fakeController) RecoverStop(context.Context, managedherder.Activation) error { return nil }
func (*fakeController) DialActorRuntime(context.Context, string) (net.Conn, error) {
	return nil, errors.New("not running")
}
func (controller *fakeController) Drain(context.Context) error {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	controller.drainCalls++
	return controller.drainErr
}

func TestFactoryBindsExactPostReadyGenerationAndAcceptors(t *testing.T) {
	plan := bindingTestPlan(t, runner.ModeNative, 2)
	controllers := []*fakeController{{}, {}}
	constructed := 0
	factory, err := NewFactory(plan, func(generation uint64) ([]managedruntime.Config, error) {
		if generation != 47 {
			t.Fatalf("generation = %d", generation)
		}
		return bindingTestConfigs(plan, generation), nil
	}, func(config managedruntime.Config, _ substrateclient.ActorEgressDialer) (RuntimeController, error) {
		if config.SlotID != plan.Slots[constructed].ID {
			t.Fatalf("constructed slot = %q", config.SlotID)
		}
		controller := controllers[constructed]
		constructed++
		return controller, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := factory(context.Background(), 47, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(binding.Acceptors.ExecutionGRPC) != 2 || len(binding.Acceptors.ActorIngress) != 2 || binding.Shutdown == nil {
		t.Fatalf("binding acceptors = %#v", binding.Acceptors)
	}
	if err := binding.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := binding.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	for index, controller := range controllers {
		if controller.drainCalls != 1 {
			t.Fatalf("controller %d drain calls = %d", index, controller.drainCalls)
		}
	}
}

func TestFactoryReturnsCleanupForPartialConstruction(t *testing.T) {
	plan := bindingTestPlan(t, runner.ModeNative, 2)
	first := &fakeController{}
	constructed := 0
	factory, err := NewFactory(plan, func(generation uint64) ([]managedruntime.Config, error) {
		return bindingTestConfigs(plan, generation), nil
	}, func(managedruntime.Config, substrateclient.ActorEgressDialer) (RuntimeController, error) {
		constructed++
		if constructed == 2 {
			return nil, errors.New("private executable path")
		}
		return first, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := factory(context.Background(), 9, nil)
	if err == nil || binding.Shutdown == nil || strings.Contains(err.Error(), "private executable path") {
		t.Fatalf("partial factory result = %#v, %v", binding, err)
	}
	if err := binding.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if first.drainCalls != 1 {
		t.Fatalf("partial controller drain calls = %d", first.drainCalls)
	}
}

func TestFactoryRejectsPolicyThatChangesOwnerPlan(t *testing.T) {
	plan := bindingTestPlan(t, runner.ModeNative, 1)
	for _, mutate := range []func([]managedruntime.Config){
		func(configs []managedruntime.Config) { configs[0].SlotID = "other-slot" },
		func(configs []managedruntime.Config) { configs[0].Generation++ },
		func(configs []managedruntime.Config) { configs[0].Runtime = materialize.ProviderClaude },
		func(configs []managedruntime.Config) { configs[0].Launcher = runner.ModeDocker },
		func(configs []managedruntime.Config) { configs[0].SlotDirectory = filepath.Join(t.TempDir(), "other") },
		func(configs []managedruntime.Config) { configs[0].Workspace = filepath.Join(t.TempDir(), "other") },
	} {
		factory, err := NewFactory(plan, func(generation uint64) ([]managedruntime.Config, error) {
			configs := bindingTestConfigs(plan, generation)
			mutate(configs)
			return configs, nil
		}, func(managedruntime.Config, substrateclient.ActorEgressDialer) (RuntimeController, error) {
			t.Fatal("controller constructed for changed owner plan")
			return nil, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := factory(context.Background(), 7, nil); err == nil {
			t.Fatal("factory accepted policy that changed the owner plan")
		}
	}
}

func bindingTestPlan(t *testing.T, launcher runner.Mode, count int) managed.Plan {
	t.Helper()
	root := t.TempDir()
	plan := managed.Plan{Capacities: 1}
	for index := 0; index < count; index++ {
		slotID := fmt.Sprintf("codex-%04d", index)
		plan.Slots = append(plan.Slots, managed.Slot{
			ID: slotID, CapacityID: "codex", Ordinal: index, Runtime: materialize.ProviderCodex,
			Launcher: launcher, SlotProfileID: "codex-native",
			SlotDirectory: filepath.Join(root, "slots", slotID), WorkspaceDirectory: filepath.Join(root, "workspaces", slotID),
		})
	}
	return plan
}

func bindingTestConfigs(plan managed.Plan, generation uint64) []managedruntime.Config {
	configs := make([]managedruntime.Config, len(plan.Slots))
	for index, slot := range plan.Slots {
		configs[index] = managedruntime.Config{
			SlotID: slot.ID, Generation: generation, Runtime: slot.Runtime, Launcher: slot.Launcher,
			SlotDirectory: slot.SlotDirectory, Workspace: slot.WorkspaceDirectory,
			Native: managedruntime.NativeConfig{
				Image: "example.invalid/runtime@sha256:" + strings.Repeat("a", 64), Executable: "/usr/local/bin/client-local",
				Arguments: []string{"managed", "runtime", "serve"}, ReadinessURL: "http://127.0.0.1:18081/readyz",
			},
		}
	}
	return configs
}
