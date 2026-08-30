// client-local separates local-owner BYD authority from the managed Substrate
// external-Worker authority boundary.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/bydctl"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/clientlocal"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedbinding"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedconnect"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedprepare"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedproviderlogin"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntime"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimeapp"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/substrateclient"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	deps := productionDependencies()
	if err := clientlocal.Execute(ctx, os.Args[1:], deps); err != nil {
		fmt.Fprintln(deps.Stderr, err)
		if errors.Is(err, clientlocal.ErrUsage) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func productionDependencies() clientlocal.Dependencies {
	return clientlocal.Dependencies{
		BYD: bydctl.Dependencies{
			Executor:         runner.NewOSExecutor(),
			Stdout:           os.Stdout,
			Stderr:           os.Stderr,
			WorkingDirectory: os.Getwd,
			LookupEnv:        os.LookupEnv,
			PollInterval:     250 * time.Millisecond,
			StopTimeout:      15 * time.Second,
		},
		Stdin:                    os.Stdin,
		Stdout:                   os.Stdout,
		Stderr:                   os.Stderr,
		LoadManagedConfig:        managed.LoadConfig,
		LoadClusterProfile:       managed.LoadClusterProfile,
		BuildManagedPlan:         managed.BuildPlan,
		LoadManagedRuntimePolicy: managedruntimepolicy.Load,
		BindManagedRuntimePolicy: managedruntimepolicy.Bind,
		PrepareManaged:           managedprepare.Prepare,
		LoginManagedProvider: func(ctx context.Context, request managedproviderlogin.Request) error {
			return managedproviderlogin.Login(ctx, request, managedproviderlogin.Dependencies{
				Executor: runner.NewOSExecutor(), LookupEnv: os.LookupEnv,
			})
		},
		LoadEnrollmentCredential: managed.LoadEnrollmentCredential,
		RunManagedRuntime:        managedruntimeapp.Execute,
		EnrollManaged:            enrollManaged,
		ConnectManaged:           connectManaged,
	}
}

func enrollManaged(ctx context.Context, profile managed.ClusterProfile, stateRoot string, plan managed.Plan, policy managedruntimepolicy.Policy, credential *managed.EphemeralCredential) (resultErr error) {
	registrations, lease, err := openIsolatedRegistrationStore(stateRoot, plan, policy)
	if err != nil {
		return err
	}
	var client *substrateclient.Client
	stored := false
	defer func() {
		var closeErr error
		if client != nil {
			closeErr = client.Close()
		}
		resultErr = finishEnrollment(resultErr, stored, closeErr, lease.Release())
	}()
	client, err = substrateclient.NewClient(profile)
	if err != nil {
		return err
	}
	broker, err := substrateclient.NewAuthBroker(client.RPC())
	if err != nil {
		return err
	}
	flow, err := managed.NewAuthFlow(broker, registrations, profile.ID(), profile.Revision())
	if err != nil {
		return err
	}
	resultErr = flow.Enroll(ctx, credential)
	stored = resultErr == nil
	return resultErr
}

func connectManaged(ctx context.Context, profile managed.ClusterProfile, stateRoot string, plan managed.Plan, policy managedruntimepolicy.Policy) (resultErr error) {
	binder, err := managedbinding.NewRuntimeConfigBinder(policy, plan)
	if err != nil {
		return err
	}
	registrations, lease, err := openIsolatedRegistrationStore(stateRoot, plan, policy)
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, labelCleanupError("release managed registration lease", lease.Release()))
	}()
	executor := runner.NewOSExecutor()
	probe := managedruntime.NewLoopbackHTTPProbe()
	factory, err := managedbinding.NewFactory(plan, binder, func(config managedruntime.Config, egress substrateclient.ActorEgressDialer) (managedbinding.RuntimeController, error) {
		return managedruntime.NewSlotControllerWithActorEgress(config, executor, probe, egress)
	})
	if err != nil {
		return err
	}
	client, err := substrateclient.NewClient(profile)
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, labelCleanupError("close managed Broker client", client.Close()))
	}()
	broker, err := substrateclient.NewAuthBroker(client.RPC())
	if err != nil {
		return err
	}
	flow, err := managed.NewAuthFlow(broker, registrations, profile.ID(), profile.Revision())
	if err != nil {
		return err
	}
	return managedconnect.Run(ctx, client.RPC(), flow, plan, factory)
}

func finishEnrollment(operationErr error, stored bool, clientCloseErr, leaseReleaseErr error) error {
	cleanupErr := errors.Join(
		labelCleanupError("close managed Broker client", clientCloseErr),
		labelCleanupError("release managed registration lease", leaseReleaseErr),
	)
	if cleanupErr == nil {
		return operationErr
	}
	if stored && operationErr == nil {
		return clientlocal.NewEnrollmentStoredCleanupWarning(cleanupErr)
	}
	return errors.Join(operationErr, cleanupErr)
}

func labelCleanupError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func openIsolatedRegistrationStore(stateRoot string, plan managed.Plan, policy managedruntimepolicy.Policy) (*managed.RegistrationStore, *managed.RegistrationLease, error) {
	if _, err := managedruntimepolicy.Bind(policy, plan); err != nil {
		return nil, nil, fmt.Errorf("bind managed runtime owner policy for registration isolation: %w", err)
	}
	runtimeRoots := managedRuntimeIsolationRoots(plan, policy)
	registrations, lease, err := managed.OpenIsolatedLeasedRegistrationStore(stateRoot, runtimeRoots...)
	if err != nil {
		return nil, nil, err
	}
	return registrations, lease, nil
}

func managedRuntimeIsolationRoots(plan managed.Plan, policy managedruntimepolicy.Policy) []string {
	roots := make([]string, 0, len(plan.Slots)*3+len(policy.Capacities))
	for _, slot := range plan.Slots {
		roots = append(roots,
			filepath.Dir(filepath.Dir(slot.SlotDirectory)),
			slot.SlotDirectory,
			slot.WorkspaceDirectory,
		)
	}
	for _, capacity := range policy.Capacities {
		roots = append(roots, capacity.ProviderHome)
	}
	return roots
}
