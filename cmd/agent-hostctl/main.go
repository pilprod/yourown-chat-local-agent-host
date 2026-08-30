// agent-hostctl validates and starts one isolated Local Agent Host slot.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/bydctl"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

var errUsage = bydctl.ErrUsage

// dependencies keeps the legacy package-local test seam unchanged while all
// command behavior lives in the reusable BYD dispatcher.
type dependencies struct {
	executor         runner.Executor
	stdout           io.Writer
	stderr           io.Writer
	workingDirectory func() (string, error)
	lookupEnv        func(string) (string, bool)
	pollInterval     time.Duration
	stopTimeout      time.Duration
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	deps := productionDependencies()
	if err := execute(ctx, os.Args[1:], deps); err != nil {
		fmt.Fprintln(deps.stderr, err)
		if errors.Is(err, errUsage) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func productionDependencies() dependencies {
	return dependencies{
		executor:         runner.NewOSExecutor(),
		stdout:           os.Stdout,
		stderr:           os.Stderr,
		workingDirectory: os.Getwd,
		lookupEnv:        os.LookupEnv,
		pollInterval:     250 * time.Millisecond,
		stopTimeout:      15 * time.Second,
	}
}

func execute(ctx context.Context, arguments []string, deps dependencies) error {
	return bydctl.Execute(ctx, arguments, bydctl.Dependencies{
		Executor:         deps.executor,
		Stdout:           deps.stdout,
		Stderr:           deps.stderr,
		WorkingDirectory: deps.workingDirectory,
		LookupEnv:        deps.lookupEnv,
		PollInterval:     deps.pollInterval,
		StopTimeout:      deps.stopTimeout,
	}, bydctl.LegacySurface())
}
