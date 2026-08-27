package managed

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestBuildPlanExpandsReplicasDeterministicallyWithoutMaterializing(t *testing.T) {
	directory := t.TempDir()
	profilePath := writeProfile(t, directory, testRunnerProfile(t, materialize.ProviderClaude, materialize.ProviderCodex))
	root := filepath.Join(directory, "not-created-managed-root")
	config := Config{
		Version: ConfigVersionV1,
		Capacities: []Capacity{
			{ID: "claude", Runtime: materialize.ProviderClaude, Launcher: runner.ModeDocker, Replicas: 1, RunnerProfile: profilePath, Root: root},
			{ID: "codex", Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative, Replicas: 2, RunnerProfile: profilePath, Root: root},
		},
	}

	first, err := BuildPlan(config)
	if err != nil {
		t.Fatalf("BuildPlan() error = %v", err)
	}
	second, err := BuildPlan(config)
	if err != nil {
		t.Fatalf("BuildPlan(second) error = %v", err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("plans differ:\nfirst=%#v\nsecond=%#v", first, second)
	}
	if first.Capacities != 2 || len(first.Slots) != 3 {
		t.Fatalf("plan = %#v", first)
	}
	wantIDs := []string{"claude-0000", "codex-0000", "codex-0001"}
	for index, slot := range first.Slots {
		if slot.ID != wantIDs[index] {
			t.Fatalf("slot[%d].ID = %q, want %q", index, slot.ID, wantIDs[index])
		}
		if slot.SlotDirectory != filepath.Join(root, "slots", slot.ID) {
			t.Fatalf("slot[%d].SlotDirectory = %q", index, slot.SlotDirectory)
		}
		if slot.WorkspaceDirectory != filepath.Join(root, "workspaces", slot.ID) {
			t.Fatalf("slot[%d].WorkspaceDirectory = %q", index, slot.WorkspaceDirectory)
		}
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("planned root was touched: stat error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, ".runtime-profile.json")); !os.IsNotExist(err) {
		t.Fatalf("profile revision pin was created: stat error = %v", err)
	}
}

func TestBuildPlanRejectsProfileWithoutSelectedRuntime(t *testing.T) {
	directory := t.TempDir()
	profilePath := writeProfile(t, directory, testRunnerProfile(t, materialize.ProviderClaude))
	config := Config{
		Version: ConfigVersionV1,
		Capacities: []Capacity{{
			ID: "codex", Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative, Replicas: 1,
			RunnerProfile: profilePath, Root: filepath.Join(directory, "managed"),
		}},
	}

	_, err := BuildPlan(config)
	if err == nil || !strings.Contains(err.Error(), "does not declare the selected runtime") {
		t.Fatalf("BuildPlan() error = %v", err)
	}
}

func TestBuildPlanKeepsExistingReplicaSlotsStableWhenCapacityGrows(t *testing.T) {
	directory := t.TempDir()
	profilePath := writeProfile(t, directory, testRunnerProfile(t, materialize.ProviderCodex))
	config := Config{
		Version: ConfigVersionV1,
		Capacities: []Capacity{{
			ID: "codex", Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative, Replicas: 2,
			RunnerProfile: profilePath, Root: filepath.Join(directory, "managed"),
		}},
	}
	initial, err := BuildPlan(config)
	if err != nil {
		t.Fatalf("BuildPlan(initial) error = %v", err)
	}
	config.Capacities[0].Replicas = 3
	expanded, err := BuildPlan(config)
	if err != nil {
		t.Fatalf("BuildPlan(expanded) error = %v", err)
	}
	if len(initial.Slots) != 2 || len(expanded.Slots) != 3 {
		t.Fatalf("slot counts = %d and %d", len(initial.Slots), len(expanded.Slots))
	}
	if !reflect.DeepEqual(initial.Slots, expanded.Slots[:len(initial.Slots)]) {
		t.Fatalf("existing replicas changed after scale-up:\ninitial=%#v\nexpanded=%#v", initial.Slots, expanded.Slots)
	}
}

func testRunnerProfile(t *testing.T, providers ...materialize.Provider) materialize.Profile {
	t.Helper()
	profile := materialize.Profile{
		Version:   materialize.ProfileVersionV1,
		ProfileID: "shared-runtime",
		Instruction: materialize.Artifact{
			Content: "trusted local instruction",
			SHA256:  materialize.ComputeDigest([]byte("trusted local instruction")),
		},
		Skills:     []materialize.Skill{},
		MCPServers: []materialize.MCPServer{},
	}
	for _, provider := range providers {
		profile.Executables = append(profile.Executables, materialize.Executable{
			Provider: provider,
			Path:     "/opt/agent-clients/" + string(provider),
			SHA256:   "sha256:" + strings.Repeat(string('1'+rune(len(profile.Executables))), 64),
			Version:  string(provider) + " test",
		})
	}
	revision, err := materialize.ComputeRevision(profile)
	if err != nil {
		t.Fatal(err)
	}
	profile.Revision = revision
	return profile
}

func writeProfile(t *testing.T, directory string, profile materialize.Profile) string {
	t.Helper()
	raw, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "runner-profile.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
