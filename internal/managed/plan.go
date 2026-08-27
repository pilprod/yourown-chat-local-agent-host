package managed

import (
	"fmt"
	"path/filepath"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

// Plan is a read-only expansion of local capacities. It is not desired state
// and carries no cluster lifecycle semantics.
type Plan struct {
	Capacities int
	Slots      []Slot
}

// Slot contains private local paths for a future launcher adapter. Do not
// include these fields, profile revisions, or executable details in public
// status. Planning does not create or verify either directory.
type Slot struct {
	ID                 string
	CapacityID         string
	Ordinal            int
	Runtime            materialize.Provider
	Launcher           runner.Mode
	RunnerProfile      string
	ProfileID          string
	ProfileRevision    string
	SlotDirectory      string
	WorkspaceDirectory string
}

// BuildPlan first enforces the single-registration slot bound, then validates
// each profile's declarative contents and expands replicas without pinning,
// materializing, probing executables, or touching slot roots. Plans requiring
// registration sharding fail before any profile is read.
func BuildPlan(config Config) (Plan, error) {
	if err := validateConfig(config); err != nil {
		return Plan{}, err
	}

	plan := Plan{Capacities: len(config.Capacities)}
	for _, capacity := range config.Capacities {
		profile, err := materialize.LoadProfile(capacity.RunnerProfile)
		if err != nil {
			return Plan{}, fmt.Errorf("validate runnerProfile for capacity %q: %w", capacity.ID, err)
		}
		if !profileSupports(profile, capacity.Runtime) {
			return Plan{}, fmt.Errorf("runnerProfile for capacity %q does not declare the selected runtime", capacity.ID)
		}
		for ordinal := 0; ordinal < capacity.Replicas; ordinal++ {
			slotID := fmt.Sprintf("%s-%04d", capacity.ID, ordinal)
			plan.Slots = append(plan.Slots, Slot{
				ID:                 slotID,
				CapacityID:         capacity.ID,
				Ordinal:            ordinal,
				Runtime:            capacity.Runtime,
				Launcher:           capacity.Launcher,
				RunnerProfile:      capacity.RunnerProfile,
				ProfileID:          profile.ProfileID,
				ProfileRevision:    profile.Revision,
				SlotDirectory:      filepath.Join(capacity.Root, "slots", slotID),
				WorkspaceDirectory: filepath.Join(capacity.Root, "workspaces", slotID),
			})
		}
	}
	return plan, nil
}

func profileSupports(profile materialize.Profile, runtime materialize.Provider) bool {
	for _, executable := range profile.Executables {
		if executable.Provider == runtime {
			return true
		}
	}
	return false
}
