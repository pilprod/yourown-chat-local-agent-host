// Package clientlocal implements the authority boundary for the client-local
// CLI. BYD delegates to the existing local A2A runner behavior; managed exposes
// only an honest, read-only doctor until a public Substrate external-Worker
// protocol exists.
package clientlocal

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/bydctl"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
)

// ErrUsage marks command-line usage failures.
var ErrUsage = bydctl.ErrUsage

// Dependencies separates BYD process effects from managed read-only planning.
type Dependencies struct {
	BYD                bydctl.Dependencies
	Stdout             io.Writer
	Stderr             io.Writer
	LoadManagedConfig  func(string) (managed.Config, error)
	LoadClusterProfile func(string) (managed.ClusterProfile, error)
	BuildManagedPlan   func(managed.Config) (managed.Plan, error)
}

// Execute dispatches one authority mode. It intentionally has no managed run,
// enroll, connect, or lifecycle command.
func Execute(ctx context.Context, arguments []string, deps Dependencies) error {
	if deps.Stdout == nil || deps.Stderr == nil {
		return fmt.Errorf("client-local output dependencies are incomplete")
	}
	if len(arguments) == 0 {
		printUsage(deps.Stderr)
		return ErrUsage
	}

	switch arguments[0] {
	case "byd":
		return bydctl.Execute(ctx, arguments[1:], deps.BYD, bydctl.ClientLocalSurface())
	case "managed":
		return executeManaged(ctx, arguments[1:], deps)
	case "help", "-h", "--help":
		printUsage(deps.Stdout)
		return nil
	default:
		printUsage(deps.Stderr)
		return fmt.Errorf("%w: unknown authority mode %q", ErrUsage, arguments[0])
	}
}

func executeManaged(ctx context.Context, arguments []string, deps Dependencies) error {
	if len(arguments) == 0 {
		printManagedUsage(deps.Stderr)
		return ErrUsage
	}
	switch arguments[0] {
	case "doctor":
		return managedDoctor(ctx, arguments[1:], deps)
	case "help", "-h", "--help":
		printManagedUsage(deps.Stdout)
		return nil
	default:
		printManagedUsage(deps.Stderr)
		return fmt.Errorf("%w: unknown managed command %q", ErrUsage, arguments[0])
	}
}

func managedDoctor(ctx context.Context, arguments []string, deps Dependencies) error {
	flags := flag.NewFlagSet("client-local managed doctor", flag.ContinueOnError)
	flags.SetOutput(deps.Stderr)
	configPath := ""
	clusterProfilePath := ""
	flags.StringVar(&configPath, "config", "", "absolute owner-only managed capacity config")
	flags.StringVar(&clusterProfilePath, "cluster-profile", "", "absolute owner-only managed cluster trust profile")
	flags.Usage = func() { printManagedDoctorUsage(flags) }
	if err := flags.Parse(arguments); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return fmt.Errorf("%w: %v", ErrUsage, err)
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("%w: unexpected positional arguments", ErrUsage)
	}
	if configPath == "" {
		return fmt.Errorf("%w: --config is required", ErrUsage)
	}
	if clusterProfilePath == "" {
		return fmt.Errorf("%w: --cluster-profile is required", ErrUsage)
	}
	if deps.LoadManagedConfig == nil || deps.LoadClusterProfile == nil || deps.BuildManagedPlan == nil {
		return fmt.Errorf("client-local managed doctor dependencies are incomplete")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	profile, err := deps.LoadClusterProfile(clusterProfilePath)
	if err != nil {
		return fmt.Errorf("validate managed cluster profile: %w", err)
	}
	configured, err := deps.LoadManagedConfig(configPath)
	if err != nil {
		return fmt.Errorf("validate managed owner config: %w", err)
	}
	plan, err := deps.BuildManagedPlan(configured)
	if err != nil {
		return fmt.Errorf("build managed advertised-capacity plan: %w", err)
	}

	fmt.Fprintf(deps.Stdout, "managed configuration valid: cluster-profile-id=%s cluster-profile-revision=%s capacities=%d advertised-slots=%d\n", profile.ID(), profile.Revision(), plan.Capacities, len(plan.Slots))
	return nil
}

func printUsage(output io.Writer) {
	fmt.Fprintln(output, "Usage:")
	fmt.Fprintln(output, "  client-local byd <doctor|run> [flags]")
	fmt.Fprintln(output, "  client-local managed doctor --config <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path>")
}

func printManagedUsage(output io.Writer) {
	fmt.Fprintln(output, "Usage: client-local managed doctor --config <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path>")
}

func printManagedDoctorUsage(flags *flag.FlagSet) {
	fmt.Fprintln(flags.Output(), "Usage: client-local managed doctor --config <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path>")
	flags.PrintDefaults()
}
