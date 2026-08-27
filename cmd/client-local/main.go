// client-local separates local-owner BYD authority from the future managed
// Substrate external-Worker authority boundary.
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
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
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
		Stdout:             os.Stdout,
		Stderr:             os.Stderr,
		LoadManagedConfig:  managed.LoadConfig,
		LoadClusterProfile: managed.LoadClusterProfile,
		BuildManagedPlan:   managed.BuildPlan,
	}
}
