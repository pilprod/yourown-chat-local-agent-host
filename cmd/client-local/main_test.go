package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/clientlocal"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestFinishEnrollmentPreservesFailureAndMarksPostSuccessCleanupNonRetryable(t *testing.T) {
	operationErr := errors.New("enrollment failed")
	closeErr := errors.New("close failed")
	releaseErr := errors.New("release failed")
	failed := finishEnrollment(operationErr, false, closeErr, releaseErr)
	for _, expected := range []error{operationErr, closeErr, releaseErr} {
		if !errors.Is(failed, expected) {
			t.Fatalf("failed enrollment lost %v: %v", expected, failed)
		}
	}

	stored := finishEnrollment(nil, true, closeErr, releaseErr)
	var warning *clientlocal.EnrollmentStoredCleanupWarning
	if !errors.As(stored, &warning) || !errors.Is(stored, closeErr) || !errors.Is(stored, releaseErr) ||
		!strings.Contains(stored.Error(), "do not retry") {
		t.Fatalf("post-success cleanup result = %v", stored)
	}
}

func TestProductionDependenciesWireBothAuthoritySurfaces(t *testing.T) {
	dependencies := productionDependencies()
	if dependencies.BYD.Executor == nil || dependencies.EnrollManaged == nil || dependencies.ConnectManaged == nil ||
		dependencies.LoadManagedRuntimePolicy == nil || dependencies.BindManagedRuntimePolicy == nil {
		t.Fatal("production dependencies do not wire both BYD and managed authority surfaces")
	}
}

func TestManagedProductionEarlyFailuresReleaseRegistrationLease(t *testing.T) {
	plan, policy := productionNativePlanPolicy(t)
	tests := []struct {
		name string
		run  func(string) error
	}{
		{name: "enroll", run: func(root string) error {
			return enrollManaged(context.Background(), managed.ClusterProfile{}, root, plan, policy, nil)
		}},
		{name: "connect", run: func(root string) error {
			return connectManaged(context.Background(), managed.ClusterProfile{}, root, plan, policy)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "registration")
			if err := test.run(root); err == nil {
				t.Fatal("production operation unexpectedly succeeded")
			}
			lease, err := managed.AcquireRegistrationLease(root)
			if err != nil {
				t.Fatalf("registration lease remained held after failure: %v", err)
			}
			if err := lease.Release(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestManagedProductionRejectsRegistrationRootInsideAgentReadableRootsBeforeCreatingIt(t *testing.T) {
	plan, policy := productionNativePlanPolicy(t)
	tests := []struct {
		name string
		root string
	}{
		{name: "capacity", root: filepath.Dir(filepath.Dir(plan.Slots[0].SlotDirectory))},
		{name: "slot", root: plan.Slots[0].SlotDirectory},
		{name: "workspace", root: plan.Slots[0].WorkspaceDirectory},
		{name: "provider home", root: filepath.Join(policy.Capacities[0].ProviderHome, "registration")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := enrollManaged(context.Background(), managed.ClusterProfile{}, test.root, plan, policy, nil)
			if err == nil || !strings.Contains(err.Error(), "must not overlap") {
				t.Fatalf("enrollManaged() error = %v", err)
			}
			if _, statErr := os.Lstat(test.root); !os.IsNotExist(statErr) {
				t.Fatalf("unsafe registration root was materialized: %v", statErr)
			}
		})
	}
}

func productionNativePlanPolicy(t *testing.T) (managed.Plan, managedruntimepolicy.Policy) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "capacity")
	plan := managed.Plan{Capacities: 1, Slots: []managed.Slot{{
		ID: "codex-0000", CapacityID: "codex", Ordinal: 0, Runtime: materialize.ProviderCodex,
		Launcher: runner.ModeNative, SlotProfileID: "codex-native",
		SlotDirectory:      filepath.Join(root, "slots", "codex-0000"),
		WorkspaceDirectory: filepath.Join(root, "workspaces", "codex-0000"),
	}}}
	policy := managedruntimepolicy.Policy{Version: managedruntimepolicy.VersionV1, Capacities: []managedruntimepolicy.Capacity{{
		ID: "codex", Launcher: runner.ModeNative,
		Image:        "registry.example/client-local@sha256:" + strings.Repeat("a", 64),
		ProviderHome: filepath.Join(base, "provider-homes", "codex"), StopTimeoutSeconds: 30,
		Native: &managedruntimepolicy.Native{
			RuntimeExecutable: "/opt/yourown-chat/client-local", ProviderExecutable: "/opt/codex/codex",
			FixedArgs: []string{"managed", "runtime", "serve"}, ReadinessPortBase: 18080,
		},
	}}}
	return plan, policy
}
