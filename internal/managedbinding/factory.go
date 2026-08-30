// Package managedbinding constructs one exact set of local slot controllers
// only after Substrate has returned the provider session generation.
package managedbinding

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedherder"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntime"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/substrateclient"
)

// RuntimeController is the complete session-owned slot boundary. The Herder
// owns lifecycle RPCs, ActorRuntimeDialer owns the A2A data plane, and Drain
// proves that no local runtime remains before the session can be replaced.
type RuntimeController interface {
	managedherder.RuntimeController
	substrateclient.ActorRuntimeDialer
	Drain(context.Context) error
}

// ConfigBinder projects owner-only policy onto the exact post-Ready
// generation. It must not read cluster desired state.
type ConfigBinder func(generation uint64) ([]managedruntime.Config, error)

// ControllerFactory constructs one slot-local controller without starting a
// runtime. It exists as a narrow test seam around managedruntime.NewSlotController.
type ControllerFactory func(managedruntime.Config, substrateclient.ActorEgressDialer) (RuntimeController, error)

// NewFactory returns the post-Ready factory consumed by the Substrate session.
// plan is cloned so later caller mutation cannot change advertised authority.
func NewFactory(plan managed.Plan, bind ConfigBinder, construct ControllerFactory) (substrateclient.SessionBindingFactory, error) {
	if len(plan.Slots) == 0 || bind == nil || construct == nil {
		return nil, fmt.Errorf("managed slot binding dependencies are incomplete")
	}
	ownedPlan := managed.Plan{Capacities: plan.Capacities, Slots: append([]managed.Slot(nil), plan.Slots...)}
	return func(ctx context.Context, generation uint64, egress substrateclient.ActorEgressDialer) (substrateclient.SessionBinding, error) {
		if ctx == nil || generation == 0 {
			return substrateclient.SessionBinding{}, fmt.Errorf("managed slot binding generation is invalid")
		}
		if err := ctx.Err(); err != nil {
			return substrateclient.SessionBinding{}, err
		}
		configs, err := bind(generation)
		if err != nil {
			return substrateclient.SessionBinding{}, fmt.Errorf("bind owner runtime policy to session generation: %w", err)
		}
		if err := validateConfigs(ownedPlan, generation, configs); err != nil {
			return substrateclient.SessionBinding{}, err
		}

		controllers := make([]RuntimeController, 0, len(configs))
		binding := substrateclient.SessionBinding{
			Acceptors: substrateclient.SessionAcceptors{
				ExecutionGRPC: make(map[string]substrateclient.ExecutionAcceptor, len(configs)),
				ActorIngress:  make(map[string]substrateclient.ActorIngressAcceptor, len(configs)),
			},
		}
		var shutdownOnce sync.Once
		var shutdownErr error
		binding.Shutdown = func(shutdownContext context.Context) error {
			shutdownOnce.Do(func() { shutdownErr = drain(shutdownContext, controllers) })
			return shutdownErr
		}

		for index, config := range configs {
			controller, err := construct(config, egress)
			if err != nil || controller == nil {
				return binding, fmt.Errorf("construct managed runtime controller for slot %d", index)
			}
			controllers = append(controllers, controller)
			service, err := managedherder.NewServiceWithContract(config.Runtime, config.RuntimeContract, controller)
			if err != nil {
				return binding, fmt.Errorf("construct managed Herder service for slot %d", index)
			}
			execution, err := managedherder.NewExecutionAcceptor(service)
			if err != nil {
				return binding, fmt.Errorf("construct managed execution acceptor for slot %d", index)
			}
			ingress, err := substrateclient.NewActorIngressAcceptor(config.SlotID, controller)
			if err != nil {
				return binding, fmt.Errorf("construct managed Actor ingress acceptor for slot %d", index)
			}
			binding.Acceptors.ExecutionGRPC[config.SlotID] = execution
			binding.Acceptors.ActorIngress[config.SlotID] = ingress
		}
		return binding, nil
	}, nil
}

func validateConfigs(plan managed.Plan, generation uint64, configs []managedruntime.Config) error {
	if len(configs) != len(plan.Slots) {
		return fmt.Errorf("managed runtime policy must bind exactly every advertised slot")
	}
	for index, slot := range plan.Slots {
		config := configs[index]
		if config.SlotID != slot.ID || config.Generation != generation || config.Runtime != slot.Runtime ||
			config.Launcher != slot.Launcher || config.SlotDirectory != slot.SlotDirectory {
			return fmt.Errorf("managed runtime policy binding differs from the advertised owner plan")
		}
		switch slot.Launcher {
		case runner.ModeNative:
			if config.Workspace != slot.WorkspaceDirectory {
				return fmt.Errorf("managed native runtime workspace differs from the advertised owner plan")
			}
		case runner.ModeDocker:
			// Docker workspace mounting is a separate owner-policy slice. Until
			// that mount is implemented, the controller fails closed on any path.
			if config.Workspace != "" {
				return fmt.Errorf("managed Docker runtime workspace is not mounted")
			}
		default:
			return fmt.Errorf("managed runtime policy binding has an unsupported launcher")
		}
	}
	return nil
}

func drain(ctx context.Context, controllers []RuntimeController) error {
	if ctx == nil {
		return fmt.Errorf("managed runtime drain context is required")
	}
	results := make(chan error, len(controllers))
	var workers sync.WaitGroup
	for _, controller := range controllers {
		workers.Add(1)
		go func(controller RuntimeController) {
			defer workers.Done()
			if controller == nil {
				results <- fmt.Errorf("managed runtime controller is unavailable")
				return
			}
			results <- controller.Drain(ctx)
		}(controller)
	}
	workers.Wait()
	close(results)
	var joined error
	for err := range results {
		if err != nil {
			joined = errors.Join(joined, err)
		}
	}
	return joined
}
