package transport

import (
	"context"
	"fmt"
	"time"
)

// ConnectorConfig is the complete non-secret input needed to construct a
// connector. Authentication and delegation proofs are intentionally not
// modeled here and must be supplied by a separate authentication boundary.
type ConnectorConfig struct {
	Cluster  ClusterProfile
	Identity SlotIdentity
}

// Validate checks the cluster profile and slot identity.
func (config ConnectorConfig) Validate() error {
	if err := config.Cluster.Validate(); err != nil {
		return fmt.Errorf("cluster: %w", err)
	}
	if err := config.Identity.Validate(); err != nil {
		return fmt.Errorf("identity: %w", err)
	}
	return nil
}

// Transport constructs connectors for one transport implementation. NewConnector
// must validate config and return a connector initially in StateStopped.
type Transport interface {
	Name() TransportName
	NewConnector(config ConnectorConfig) (Connector, error)
}

// Connector owns one outbound connection for one slot.
//
// Implementations must make Start, Stop, and Status safe for concurrent use.
// Start returns when the connector is ready or startup fails; its context only
// bounds startup. Stop is idempotent, cancels reconnect attempts, and returns
// after connector resources are released. A stopped connector may be started
// again. Provider processes and credentials are outside this lifecycle.
type Connector interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Status() ConnectorStatus
}

// ConnectorState is the externally observable lifecycle state of a connector.
type ConnectorState string

const (
	// StateStopped means the connector owns no active connection resources.
	StateStopped ConnectorState = "stopped"
	// StateStarting means initial connection establishment is in progress.
	StateStarting ConnectorState = "starting"
	// StateReady means the cluster can route work to this slot.
	StateReady ConnectorState = "ready"
	// StateReconnecting means an established connector is restoring an outbound
	// connection after an interruption.
	StateReconnecting ConnectorState = "reconnecting"
	// StateStopping means the connector is releasing connection resources.
	StateStopping ConnectorState = "stopping"
	// StateFailed means startup, reconnection, or shutdown failed.
	StateFailed ConnectorState = "failed"
)

// Validate checks that state is one of the defined lifecycle states.
func (state ConnectorState) Validate() error {
	switch state {
	case StateStopped, StateStarting, StateReady, StateReconnecting, StateStopping, StateFailed:
		return nil
	default:
		return fmt.Errorf("unknown connector state %q", state)
	}
}

// CanTransitionTo reports whether next is a valid lifecycle transition. An
// unchanged state is valid so status publication can be idempotent.
func (state ConnectorState) CanTransitionTo(next ConnectorState) bool {
	if state.Validate() != nil || next.Validate() != nil {
		return false
	}
	if state == next {
		return true
	}
	switch state {
	case StateStopped:
		return next == StateStarting
	case StateStarting:
		return next == StateReady || next == StateStopping || next == StateFailed
	case StateReady:
		return next == StateReconnecting || next == StateStopping || next == StateFailed
	case StateReconnecting:
		return next == StateReady || next == StateStopping || next == StateFailed
	case StateStopping:
		return next == StateStopped || next == StateFailed
	case StateFailed:
		return next == StateStarting || next == StateStopping || next == StateStopped
	default:
		return false
	}
}

// ConnectorStatus is safe to expose through a local CLI or UI. It contains no
// endpoint, authentication material, provider data, task data, or error text.
type ConnectorStatus struct {
	State     ConnectorState
	ChangedAt time.Time
}

// Validate checks the lifecycle state and requires a timestamp for the current
// state observation.
func (status ConnectorStatus) Validate() error {
	if err := status.State.Validate(); err != nil {
		return err
	}
	if status.ChangedAt.IsZero() {
		return fmt.Errorf("connector status change time is required")
	}
	return nil
}
