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

// Slot contains one advertised local execution slot and its private paths for
// a future launcher adapter. It deliberately carries no agent desired-state
// profile, instructions, skills, MCP configuration, or executable selection.
// SlotProfileID is a reference to server-issued scheduling
// authority, not an agent/runtime profile selected by the cluster. Planning
// does not create or verify either directory.
type Slot struct {
	ID                 string
	CapacityID         string
	Ordinal            int
	Runtime            materialize.Provider
	Launcher           runner.Mode
	SlotProfileID      string
	SlotDirectory      string
	WorkspaceDirectory string
}

// BuildPlan validates and expands advertised capacity without materializing
// cluster-owned desired state, probing executables, or touching slot roots.
// Plans requiring registration sharding fail before any paths are used.
func BuildPlan(config Config) (Plan, error) {
	if err := validateConfig(config); err != nil {
		return Plan{}, err
	}

	plan := Plan{Capacities: len(config.Capacities)}
	for _, capacity := range config.Capacities {
		for ordinal := 0; ordinal < capacity.Slots; ordinal++ {
			slotID := fmt.Sprintf("%s-%04d", capacity.ID, ordinal)
			plan.Slots = append(plan.Slots, Slot{
				ID:                 slotID,
				CapacityID:         capacity.ID,
				Ordinal:            ordinal,
				Runtime:            capacity.Runtime,
				Launcher:           capacity.Launcher,
				SlotProfileID:      capacity.SlotProfileID,
				SlotDirectory:      filepath.Join(capacity.Root, "slots", slotID),
				WorkspaceDirectory: filepath.Join(capacity.Root, "workspaces", slotID),
			})
		}
	}
	return plan, nil
}
