// client-local separates local-owner BYD authority from the managed Substrate
// external-Worker authority boundary.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/bydctl"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/clientlocal"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimeapp"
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
		Stdout:                   os.Stdout,
		Stderr:                   os.Stderr,
		LoadManagedConfig:        managed.LoadConfig,
		LoadClusterProfile:       managed.LoadClusterProfile,
		BuildManagedPlan:         managed.BuildPlan,
		LoadEnrollmentCredential: managed.LoadEnrollmentCredential,
		RunManagedRuntime:        managedruntimeapp.Execute,
		EnrollManaged: func(ctx context.Context, profile managed.ClusterProfile, stateRoot string, credential *managed.EphemeralCredential) (resultErr error) {
			registrations, lease, err := managed.OpenLeasedRegistrationStore(stateRoot)
			if err != nil {
				return err
			}
			defer func() {
				resultErr = errors.Join(resultErr, lease.Release())
			}()
			client, err := substrateclient.NewClient(profile)
			if err != nil {
				return err
			}
			defer client.Close()
			broker, err := substrateclient.NewAuthBroker(client.RPC())
			if err != nil {
				return err
			}
			flow, err := managed.NewAuthFlow(broker, registrations, profile.ID(), profile.Revision())
			if err != nil {
				return err
			}
			return flow.Enroll(ctx, credential)
		},
	}
}
