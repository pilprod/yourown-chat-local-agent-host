// Package clientlocal implements the authority boundary for the client-local
// CLI. BYD delegates to the existing local A2A runner behavior; managed owns a
// durable Substrate external-provider registration and declarative slots.
package clientlocal

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/bydctl"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedprepare"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedproviderlogin"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
)

// ErrUsage marks command-line usage failures.
var ErrUsage = bydctl.ErrUsage

// Dependencies separates BYD process effects from managed planning, explicit
// local preparation, enrollment, and connection effects.
type Dependencies struct {
	BYD                      bydctl.Dependencies
	Stdin                    io.Reader
	Stdout                   io.Writer
	Stderr                   io.Writer
	LoadManagedConfig        func(string) (managed.Config, error)
	LoadClusterProfile       func(string) (managed.ClusterProfile, error)
	BuildManagedPlan         func(managed.Config) (managed.Plan, error)
	LoadManagedRuntimePolicy func(string) (managedruntimepolicy.Policy, error)
	BindManagedRuntimePolicy func(managedruntimepolicy.Policy, managed.Plan) (managedruntimepolicy.BoundPlan, error)
	PrepareManaged           func(context.Context, managed.Plan, managedruntimepolicy.Policy) (managedprepare.Result, error)
	LoginManagedProvider     func(context.Context, managedproviderlogin.Request) error
	LoadEnrollmentCredential func(string) (*managed.EphemeralCredential, error)
	EnrollManaged            func(context.Context, managed.ClusterProfile, string, managed.Plan, managedruntimepolicy.Policy, *managed.EphemeralCredential) error
	ConnectManaged           func(context.Context, managed.ClusterProfile, string, managed.Plan, managedruntimepolicy.Policy) error
	RunManagedRuntime        func(context.Context, []string, io.Writer, io.Writer) error
}

// Execute dispatches one authority mode. Managed enrollment is explicit and
// separate from the long-lived Connect/lifecycle command.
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
	case "prepare":
		return managedPrepare(ctx, arguments[1:], deps)
	case "provider":
		return managedProvider(ctx, arguments[1:], deps)
	case "enroll":
		return managedEnroll(ctx, arguments[1:], deps)
	case "connect":
		return managedConnect(ctx, arguments[1:], deps)
	case "runtime":
		if deps.RunManagedRuntime == nil {
			return fmt.Errorf("client-local managed runtime dependency is incomplete")
		}
		return deps.RunManagedRuntime(ctx, arguments[1:], deps.Stdout, deps.Stderr)
	case "help", "-h", "--help":
		printManagedUsage(deps.Stdout)
		return nil
	default:
		printManagedUsage(deps.Stderr)
		return fmt.Errorf("%w: unknown managed command %q", ErrUsage, arguments[0])
	}
}

func managedProvider(ctx context.Context, arguments []string, deps Dependencies) error {
	if len(arguments) == 0 {
		printManagedProviderUsage(deps.Stderr)
		return ErrUsage
	}
	switch arguments[0] {
	case "login":
		return managedProviderLogin(ctx, arguments[1:], deps)
	case "help", "-h", "--help":
		printManagedProviderUsage(deps.Stdout)
		return nil
	default:
		printManagedProviderUsage(deps.Stderr)
		return fmt.Errorf("%w: unknown managed provider command %q", ErrUsage, arguments[0])
	}
}

func managedProviderLogin(ctx context.Context, arguments []string, deps Dependencies) error {
	flags := flag.NewFlagSet("client-local managed provider login", flag.ContinueOnError)
	flags.SetOutput(deps.Stderr)
	configPath := ""
	runtimePolicyPath := ""
	slotID := ""
	deviceAuth := false
	flags.StringVar(&configPath, "config", "", "absolute owner-only managed capacity config")
	flags.StringVar(&runtimePolicyPath, "runtime-policy", "", "absolute owner-only managed runtime policy")
	flags.StringVar(&slotID, "slot", "", "exact owner-configured managed slot ID")
	flags.BoolVar(&deviceAuth, "device-auth", false, "use Codex beta device-code login instead of the browser callback")
	flags.Usage = func() { printManagedProviderLoginUsage(flags) }
	if err := flags.Parse(arguments); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return fmt.Errorf("%w: %v", ErrUsage, err)
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("%w: unexpected positional arguments", ErrUsage)
	}
	for _, required := range []struct{ name, value string }{
		{name: "--config", value: configPath},
		{name: "--runtime-policy", value: runtimePolicyPath},
		{name: "--slot", value: slotID},
	} {
		if required.value == "" {
			return fmt.Errorf("%w: %s is required", ErrUsage, required.name)
		}
	}
	if deps.Stdin == nil || deps.LoadManagedConfig == nil || deps.BuildManagedPlan == nil ||
		deps.LoadManagedRuntimePolicy == nil || deps.BindManagedRuntimePolicy == nil || deps.LoginManagedProvider == nil {
		return fmt.Errorf("client-local managed provider login dependencies are incomplete")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	configured, err := deps.LoadManagedConfig(configPath)
	if err != nil {
		return fmt.Errorf("validate managed owner config: %w", err)
	}
	plan, err := deps.BuildManagedPlan(configured)
	if err != nil {
		return fmt.Errorf("build managed advertised-capacity plan: %w", err)
	}
	policy, err := deps.LoadManagedRuntimePolicy(runtimePolicyPath)
	if err != nil {
		return fmt.Errorf("validate managed runtime policy: %w", err)
	}
	bound, err := deps.BindManagedRuntimePolicy(policy, plan)
	if err != nil {
		return fmt.Errorf("bind managed runtime policy: %w", err)
	}
	request := managedproviderlogin.Request{
		BoundPlan: bound, SlotID: slotID, DeviceAuth: deviceAuth,
		Streams: managedproviderlogin.Streams{Stdin: deps.Stdin, Stdout: deps.Stdout, Stderr: deps.Stderr},
	}
	if err := deps.LoginManagedProvider(ctx, request); err != nil {
		return fmt.Errorf("run managed provider login: %w", err)
	}
	return nil
}

func managedPrepare(ctx context.Context, arguments []string, deps Dependencies) error {
	flags := flag.NewFlagSet("client-local managed prepare", flag.ContinueOnError)
	flags.SetOutput(deps.Stderr)
	configPath := ""
	runtimePolicyPath := ""
	flags.StringVar(&configPath, "config", "", "absolute owner-only managed capacity config")
	flags.StringVar(&runtimePolicyPath, "runtime-policy", "", "absolute owner-only managed runtime policy")
	flags.Usage = func() { printManagedPrepareUsage(flags) }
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
	if runtimePolicyPath == "" {
		return fmt.Errorf("%w: --runtime-policy is required", ErrUsage)
	}
	if deps.LoadManagedConfig == nil || deps.BuildManagedPlan == nil ||
		deps.LoadManagedRuntimePolicy == nil || deps.PrepareManaged == nil {
		return fmt.Errorf("client-local managed prepare dependencies are incomplete")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	configured, err := deps.LoadManagedConfig(configPath)
	if err != nil {
		return fmt.Errorf("validate managed owner config: %w", err)
	}
	plan, err := deps.BuildManagedPlan(configured)
	if err != nil {
		return fmt.Errorf("build managed advertised-capacity plan: %w", err)
	}
	policy, err := deps.LoadManagedRuntimePolicy(runtimePolicyPath)
	if err != nil {
		return fmt.Errorf("validate managed runtime policy: %w", err)
	}
	result, err := deps.PrepareManaged(ctx, plan, policy)
	if err != nil {
		return fmt.Errorf("prepare managed local directories: %w", err)
	}
	fmt.Fprintf(deps.Stdout, "managed local directories prepared: capacities=%d advertised-slots=%d directories=%d\n", result.Capacities, result.Slots, result.Directories)
	return nil
}

func managedConnect(ctx context.Context, arguments []string, deps Dependencies) error {
	flags := flag.NewFlagSet("client-local managed connect", flag.ContinueOnError)
	flags.SetOutput(deps.Stderr)
	configPath := ""
	runtimePolicyPath := ""
	clusterProfilePath := ""
	stateRoot := ""
	flags.StringVar(&configPath, "config", "", "absolute owner-only managed capacity config")
	flags.StringVar(&runtimePolicyPath, "runtime-policy", "", "absolute owner-only managed runtime policy")
	flags.StringVar(&clusterProfilePath, "cluster-profile", "", "absolute owner-only managed cluster trust profile")
	flags.StringVar(&stateRoot, "state-root", "", "absolute owner-private managed registration directory")
	flags.Usage = func() { printManagedConnectUsage(flags) }
	if err := flags.Parse(arguments); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return fmt.Errorf("%w: %v", ErrUsage, err)
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("%w: unexpected positional arguments", ErrUsage)
	}
	for _, required := range []struct{ name, value string }{
		{name: "--config", value: configPath},
		{name: "--runtime-policy", value: runtimePolicyPath},
		{name: "--cluster-profile", value: clusterProfilePath},
		{name: "--state-root", value: stateRoot},
	} {
		if required.value == "" {
			return fmt.Errorf("%w: %s is required", ErrUsage, required.name)
		}
	}
	if deps.LoadManagedConfig == nil || deps.LoadManagedRuntimePolicy == nil || deps.BindManagedRuntimePolicy == nil ||
		deps.LoadClusterProfile == nil || deps.BuildManagedPlan == nil || deps.ConnectManaged == nil {
		return fmt.Errorf("client-local managed connect dependencies are incomplete")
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
	policy, err := deps.LoadManagedRuntimePolicy(runtimePolicyPath)
	if err != nil {
		return fmt.Errorf("validate managed runtime policy: %w", err)
	}
	if _, err := deps.BindManagedRuntimePolicy(policy, plan); err != nil {
		return fmt.Errorf("bind managed runtime policy: %w", err)
	}
	if err := deps.ConnectManaged(ctx, profile, stateRoot, plan, policy); err != nil {
		return fmt.Errorf("run managed client connection: %w", err)
	}
	return nil
}

func managedEnroll(ctx context.Context, arguments []string, deps Dependencies) error {
	flags := flag.NewFlagSet("client-local managed enroll", flag.ContinueOnError)
	flags.SetOutput(deps.Stderr)
	configPath := ""
	runtimePolicyPath := ""
	clusterProfilePath := ""
	stateRoot := ""
	enrollmentCredentialPath := ""
	flags.StringVar(&configPath, "config", "", "absolute owner-only managed capacity config")
	flags.StringVar(&runtimePolicyPath, "runtime-policy", "", "absolute owner-only managed runtime policy")
	flags.StringVar(&clusterProfilePath, "cluster-profile", "", "absolute owner-only managed cluster trust profile")
	flags.StringVar(&stateRoot, "state-root", "", "absolute owner-private managed registration directory")
	flags.StringVar(&enrollmentCredentialPath, "enrollment-token-file", "", "absolute owner-only single-use enrollment token file")
	flags.Usage = func() { printManagedEnrollUsage(flags) }
	if err := flags.Parse(arguments); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return fmt.Errorf("%w: %v", ErrUsage, err)
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("%w: unexpected positional arguments", ErrUsage)
	}
	for _, required := range []struct{ name, value string }{
		{name: "--config", value: configPath},
		{name: "--runtime-policy", value: runtimePolicyPath},
		{name: "--cluster-profile", value: clusterProfilePath},
		{name: "--state-root", value: stateRoot},
		{name: "--enrollment-token-file", value: enrollmentCredentialPath},
	} {
		if required.value == "" {
			return fmt.Errorf("%w: %s is required", ErrUsage, required.name)
		}
	}
	if deps.LoadManagedConfig == nil || deps.LoadManagedRuntimePolicy == nil || deps.BindManagedRuntimePolicy == nil ||
		deps.LoadClusterProfile == nil || deps.BuildManagedPlan == nil || deps.LoadEnrollmentCredential == nil || deps.EnrollManaged == nil {
		return fmt.Errorf("client-local managed enrollment dependencies are incomplete")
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
	policy, err := deps.LoadManagedRuntimePolicy(runtimePolicyPath)
	if err != nil {
		return fmt.Errorf("validate managed runtime policy: %w", err)
	}
	if _, err := deps.BindManagedRuntimePolicy(policy, plan); err != nil {
		return fmt.Errorf("bind managed runtime policy: %w", err)
	}
	credential, err := deps.LoadEnrollmentCredential(enrollmentCredentialPath)
	if err != nil {
		return fmt.Errorf("load managed enrollment credential: %w", err)
	}
	defer credential.Destroy()
	if err := deps.EnrollManaged(ctx, profile, stateRoot, plan, policy, credential); err != nil {
		var cleanupWarning *EnrollmentStoredCleanupWarning
		if !errors.As(err, &cleanupWarning) {
			return fmt.Errorf("enroll managed client: %w", err)
		}
		printManagedEnrollmentStored(deps.Stdout, profile)
		fmt.Fprintln(deps.Stderr, cleanupWarning)
		return nil
	}
	printManagedEnrollmentStored(deps.Stdout, profile)
	return nil
}

func printManagedEnrollmentStored(output io.Writer, profile managed.ClusterProfile) {
	fmt.Fprintf(output, "managed enrollment stored: cluster-profile-id=%s cluster-profile-revision=%s\n", profile.ID(), profile.Revision())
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
	fmt.Fprintln(output, "  client-local managed prepare --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path>")
	fmt.Fprintln(output, "  client-local managed provider login --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --slot <exact-id> [--device-auth]")
	fmt.Fprintln(output, "  client-local managed enroll --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path> --state-root <absolute-private-directory> --enrollment-token-file <absolute-owner-only-path>")
	fmt.Fprintln(output, "  client-local managed connect --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path> --state-root <absolute-private-directory>")
	fmt.Fprintln(output, "  client-local managed runtime serve --listen <loopback-ip:port> [--container]")
}

func printManagedUsage(output io.Writer) {
	fmt.Fprintln(output, "Usage:")
	fmt.Fprintln(output, "  client-local managed doctor --config <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path>")
	fmt.Fprintln(output, "  client-local managed prepare --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path>")
	fmt.Fprintln(output, "  client-local managed provider login --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --slot <exact-id> [--device-auth]")
	fmt.Fprintln(output, "  client-local managed enroll --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path> --state-root <absolute-private-directory> --enrollment-token-file <absolute-owner-only-path>")
	fmt.Fprintln(output, "  client-local managed connect --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path> --state-root <absolute-private-directory>")
	fmt.Fprintln(output, "  client-local managed runtime serve --listen <loopback-ip:port> [--container]")
}

func printManagedDoctorUsage(flags *flag.FlagSet) {
	fmt.Fprintln(flags.Output(), "Usage: client-local managed doctor --config <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path>")
	flags.PrintDefaults()
}

func printManagedPrepareUsage(flags *flag.FlagSet) {
	fmt.Fprintln(flags.Output(), "Usage: client-local managed prepare --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path>")
	flags.PrintDefaults()
}

func printManagedProviderUsage(output io.Writer) {
	fmt.Fprintln(output, "Usage:")
	fmt.Fprintln(output, "  client-local managed provider login --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --slot <exact-id> [--device-auth]")
}

func printManagedProviderLoginUsage(flags *flag.FlagSet) {
	fmt.Fprintln(flags.Output(), "Usage: client-local managed provider login --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --slot <exact-id> [--device-auth]")
	flags.PrintDefaults()
}

func printManagedEnrollUsage(flags *flag.FlagSet) {
	fmt.Fprintln(flags.Output(), "Usage: client-local managed enroll --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path> --state-root <absolute-private-directory> --enrollment-token-file <absolute-owner-only-path>")
	flags.PrintDefaults()
}

func printManagedConnectUsage(flags *flag.FlagSet) {
	fmt.Fprintln(flags.Output(), "Usage: client-local managed connect --config <absolute-owner-only-path> --runtime-policy <absolute-owner-only-path> --cluster-profile <absolute-owner-only-path> --state-root <absolute-private-directory>")
	flags.PrintDefaults()
}
