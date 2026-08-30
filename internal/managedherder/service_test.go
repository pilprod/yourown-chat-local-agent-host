package managedherder

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/agent-substrate/substrate/pkg/proto/ateletpb"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	testWorkerUID = "11111111-1111-4111-8111-111111111111"
	testActorUID  = "22222222-2222-4222-8222-222222222222"
	testImage     = "registry.example/coding-agent@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type recordingController struct {
	mu           sync.Mutex
	starts       []Activation
	stops        []Activation
	recoveries   []Activation
	startError   error
	stopError    error
	recoverError error
}

func (controller *recordingController) Start(_ context.Context, activation Activation) error {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	controller.starts = append(controller.starts, cloneActivation(activation))
	return controller.startError
}

func (controller *recordingController) Stop(_ context.Context, activation Activation) error {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	controller.stops = append(controller.stops, cloneActivation(activation))
	return controller.stopError
}

func (controller *recordingController) RecoverStop(_ context.Context, activation Activation) error {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	controller.recoveries = append(controller.recoveries, cloneActivation(activation))
	return controller.recoverError
}

func TestServiceRunRetryAndTerminateAreIdempotent(t *testing.T) {
	controller := &recordingController{}
	service, err := NewService(materialize.ProviderCodex, controller)
	if err != nil {
		t.Fatal(err)
	}
	request := validRunRequest(materialize.ProviderCodex)

	for range 2 {
		if _, err := service.Run(context.Background(), request); err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	}
	if len(controller.starts) != 2 {
		t.Fatalf("Start calls = %d, want 2 idempotent controller entries", len(controller.starts))
	}
	activation := controller.starts[0]
	if activation.Runtime != materialize.ProviderCodex || activation.Digest() == "" || string(activation.ConfigJSON) != string(validConfig(materialize.ProviderCodex)) {
		t.Fatalf("Start activation = %v", activation)
	}

	terminate := terminateFor(request)
	for range 2 {
		if _, err := service.Terminate(context.Background(), terminate); err != nil {
			t.Fatalf("Terminate() error = %v", err)
		}
	}
	if len(controller.stops) != 1 {
		t.Fatalf("Stop calls = %d, want 1", len(controller.stops))
	}
}

func TestServiceRejectsRuntimeMismatchAndClusterCommand(t *testing.T) {
	controller := &recordingController{}
	service, _ := NewService(materialize.ProviderClaude, controller)
	if _, err := service.Run(context.Background(), validRunRequest(materialize.ProviderCodex)); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("runtime mismatch code = %s, want InvalidArgument", status.Code(err))
	}

	request := validRunRequest(materialize.ProviderClaude)
	request.Spec.Containers[0].Command = []string{"/bin/sh"}
	if _, err := service.Run(context.Background(), request); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("cluster command code = %s, want InvalidArgument", status.Code(err))
	}
	if len(controller.starts) != 0 {
		t.Fatalf("Start calls = %d, want 0", len(controller.starts))
	}
}

func TestServiceAcceptsCompilerPortableConfigForOwnerSelectedKagentCodexContract(t *testing.T) {
	request := validRunRequest(materialize.ProviderCodex)
	request.Spec.Containers[0].Env[0].Value = string(validKagentCodexConfig())

	kagentController := &recordingController{}
	kagent, err := NewServiceWithContract(materialize.ProviderCodex, managedruntimecontract.KagentCodexV1, kagentController)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kagent.Run(context.Background(), request); err != nil {
		t.Fatalf("kagent Run() error = %v", err)
	}
	if len(kagentController.starts) != 1 || string(kagentController.starts[0].ConfigJSON) != string(validKagentCodexConfig()) {
		t.Fatalf("kagent activation = %#v", kagentController.starts)
	}

	request.Spec.Containers[0].Env[0].Value = strings.Replace(
		string(validKagentCodexConfig()), `}}}`, `},"mcpGrants":[{"id":"mcp-`+strings.Repeat("a", 64)+`","tools":["lookup"]}]}}`, 1,
	)
	if _, err := kagent.Run(context.Background(), request); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("kagent Run(unmaterialized MCP grant) code = %s", status.Code(err))
	}

	widened := validRunRequest(materialize.ProviderCodex)
	widened.Spec.Containers[0].Env[0].Value = strings.Replace(string(validKagentCodexConfig()), `"root":`, `"networkAccess":"enabled","root":`, 1)
	widenedService, err := NewServiceWithContract(materialize.ProviderCodex, managedruntimecontract.KagentCodexV1, &recordingController{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := widenedService.Run(context.Background(), widened); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("kagent Run(widened network) code = %s", status.Code(err))
	}

	if _, err := NewServiceWithContract(materialize.ProviderClaude, managedruntimecontract.KagentCodexV1, &recordingController{}); err == nil {
		t.Fatal("NewServiceWithContract() accepted Claude for kagent Codex")
	}
}

func TestServiceRejectsArbitraryEnvironmentAndNonPinnedImage(t *testing.T) {
	controller := &recordingController{}
	service, _ := NewService(materialize.ProviderCodex, controller)
	request := validRunRequest(materialize.ProviderCodex)
	request.Spec.Containers[0].Env = append(request.Spec.Containers[0].Env, &ateletpb.EnvEntry{Name: "OPENAI_API_KEY", Value: "secret-value"})
	if _, err := service.Run(context.Background(), request); status.Code(err) != codes.InvalidArgument || strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("environment rejection = %v", err)
	}

	request = validRunRequest(materialize.ProviderCodex)
	request.Spec.Containers[0].Image = "registry.example/coding-agent:latest"
	if _, err := service.Run(context.Background(), request); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("mutable image rejection code = %s", status.Code(err))
	}
}

func TestServiceRejectsIgnoredContainerFieldsBeforeIdempotency(t *testing.T) {
	mutations := []struct {
		name   string
		mutate func(*ateletpb.Container)
	}{
		{name: "container name", mutate: func(container *ateletpb.Container) { container.Name = "other" }},
		{name: "arguments", mutate: func(container *ateletpb.Container) { container.Args = []string{"--override"} }},
		{name: "volume mount", mutate: func(container *ateletpb.Container) {
			container.VolumeMounts = []*ateletpb.VolumeMount{{Name: "workspace", MountPath: "/workspace"}}
		}},
		{name: "security context", mutate: func(container *ateletpb.Container) { container.SecurityContext = &ateletpb.SecurityContext{} }},
		{name: "readiness timeout", mutate: func(container *ateletpb.Container) { container.Readyz.TimeoutSeconds = readinessTimeoutSeconds - 1 }},
		{name: "container resources", mutate: func(container *ateletpb.Container) { container.Resources = &ateletpb.ResourceLimits{CpuMillis: 1} }},
	}
	for _, test := range mutations {
		t.Run(test.name, func(t *testing.T) {
			controller := &recordingController{}
			service, _ := NewService(materialize.ProviderCodex, controller)
			request := validRunRequest(materialize.ProviderCodex)
			test.mutate(request.Spec.Containers[0])
			if _, err := service.Run(context.Background(), request); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("Run() code = %s, want InvalidArgument", status.Code(err))
			}
			if len(controller.starts) != 0 {
				t.Fatalf("Start calls = %d, want 0", len(controller.starts))
			}
		})
	}

	service, _ := NewService(materialize.ProviderCodex, &recordingController{})
	request := validRunRequest(materialize.ProviderCodex)
	request.Spec.Volumes = []*ateletpb.Volume{{Name: "workspace"}}
	if _, err := service.Run(context.Background(), request); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("Run() with WorkloadSpec volume code = %s, want InvalidArgument", status.Code(err))
	}
}

func TestServiceRejectsUnknownProtoFieldsFailClosed(t *testing.T) {
	unknown := []byte{0xf8, 0x07, 0x01}
	mutations := []struct {
		name   string
		mutate func(*ateletpb.RunRequest)
	}{
		{name: "Run", mutate: func(request *ateletpb.RunRequest) { request.ProtoReflect().SetUnknown(unknown) }},
		{name: "WorkloadSpec", mutate: func(request *ateletpb.RunRequest) { request.Spec.ProtoReflect().SetUnknown(unknown) }},
		{name: "Container", mutate: func(request *ateletpb.RunRequest) { request.Spec.Containers[0].ProtoReflect().SetUnknown(unknown) }},
		{name: "EnvEntry", mutate: func(request *ateletpb.RunRequest) {
			request.Spec.Containers[0].Env[0].ProtoReflect().SetUnknown(unknown)
		}},
		{name: "Readyz", mutate: func(request *ateletpb.RunRequest) {
			request.Spec.Containers[0].Readyz.ProtoReflect().SetUnknown(unknown)
		}},
		{name: "HTTPGet", mutate: func(request *ateletpb.RunRequest) {
			request.Spec.Containers[0].Readyz.HttpGet.ProtoReflect().SetUnknown(unknown)
		}},
	}
	for _, test := range mutations {
		t.Run(test.name, func(t *testing.T) {
			controller := &recordingController{}
			service, _ := NewService(materialize.ProviderCodex, controller)
			request := validRunRequest(materialize.ProviderCodex)
			test.mutate(request)
			if _, err := service.Run(context.Background(), request); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("unknown %s field code = %s, want InvalidArgument", test.name, status.Code(err))
			}
			if len(controller.starts) != 0 {
				t.Fatal("unknown proto field reached runtime controller")
			}
		})
	}

	controller := &recordingController{}
	service, _ := NewService(materialize.ProviderCodex, controller)
	request := validRunRequest(materialize.ProviderCodex)
	if _, err := service.Run(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	terminate := terminateFor(request)
	terminate.ProtoReflect().SetUnknown(unknown)
	if _, err := service.Terminate(context.Background(), terminate); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown Terminate field code = %s, want InvalidArgument", status.Code(err))
	}
	if len(controller.stops) != 0 {
		t.Fatal("unknown Terminate field reached runtime controller")
	}

	freshController := &recordingController{}
	freshService, _ := NewService(materialize.ProviderCodex, freshController)
	freshTerminate := terminateFor(validRunRequest(materialize.ProviderCodex))
	freshTerminate.Spec.ProtoReflect().SetUnknown(unknown)
	if _, err := freshService.Terminate(context.Background(), freshTerminate); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown Terminate WorkloadSpec code = %s, want InvalidArgument", status.Code(err))
	}
	if len(freshController.recoveries) != 0 {
		t.Fatal("unknown Terminate WorkloadSpec reached recovery controller")
	}
}

func TestServiceFencesDifferentActorAndSanitizesControllerError(t *testing.T) {
	controller := &recordingController{}
	service, _ := NewService(materialize.ProviderCodex, controller)
	request := validRunRequest(materialize.ProviderCodex)
	if _, err := service.Run(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	other := validRunRequest(materialize.ProviderCodex)
	other.ActorUid = "33333333-3333-4333-8333-333333333333"
	if _, err := service.Run(context.Background(), other); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("other Actor code = %s, want FailedPrecondition", status.Code(err))
	}

	controller.stopError = errors.New("local path /private/secret")
	_, err := service.Terminate(context.Background(), terminateFor(request))
	if status.Code(err) != codes.Unavailable || strings.Contains(err.Error(), "/private/secret") {
		t.Fatalf("Stop error = %v", err)
	}
}

func TestServiceUnknownFailedStartRemainsExactlyTerminable(t *testing.T) {
	controller := &recordingController{startError: errors.Join(errors.New("local failure"), ErrRuntimeLifecycleUnknown)}
	service, _ := NewService(materialize.ProviderCodex, controller)
	request := validRunRequest(materialize.ProviderCodex)
	if _, err := service.Run(context.Background(), request); status.Code(err) != codes.Unavailable {
		t.Fatalf("unknown Start code = %s, want Unavailable", status.Code(err))
	}
	other := validRunRequest(materialize.ProviderCodex)
	other.ActorUid = "33333333-3333-4333-8333-333333333333"
	if _, err := service.Run(context.Background(), other); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("other Actor after unknown Start code = %s, want FailedPrecondition", status.Code(err))
	}
	if _, err := service.Terminate(context.Background(), terminateFor(request)); err != nil {
		t.Fatalf("Terminate() unknown Start = %v", err)
	}
	if len(controller.stops) != 1 {
		t.Fatalf("Stop calls = %d, want 1", len(controller.stops))
	}
}

func TestServiceFreshTerminateRecoversExactlyOnce(t *testing.T) {
	controller := &recordingController{}
	service, err := NewService(materialize.ProviderCodex, controller)
	if err != nil {
		t.Fatal(err)
	}
	request := terminateFor(validRunRequest(materialize.ProviderCodex))
	for range 2 {
		if _, err := service.Terminate(context.Background(), request); err != nil {
			t.Fatalf("Terminate() = %v", err)
		}
	}
	if len(controller.recoveries) != 1 {
		t.Fatalf("RecoverStop calls = %d, want 1", len(controller.recoveries))
	}
	if controller.recoveries[0].TerminationDigest() == "" || controller.recoveries[0].Digest() == "" {
		t.Fatal("recovery activation lacks exact digests")
	}
}

func TestServiceFreshTerminateFailsClosedWhenRecoveryIsUnknown(t *testing.T) {
	controller := &recordingController{recoverError: ErrRuntimeLifecycleUnknown}
	service, _ := NewService(materialize.ProviderCodex, controller)
	request := terminateFor(validRunRequest(materialize.ProviderCodex))
	if _, err := service.Terminate(context.Background(), request); status.Code(err) != codes.Unavailable {
		t.Fatalf("Terminate() recovery code = %s, want Unavailable", status.Code(err))
	}
	if _, err := service.Terminate(context.Background(), request); status.Code(err) != codes.Unavailable {
		t.Fatalf("Terminate() recovery retry code = %s, want Unavailable", status.Code(err))
	}
	if len(controller.recoveries) != 2 {
		t.Fatalf("RecoverStop retry calls = %d, want 2", len(controller.recoveries))
	}
}

func TestServiceRejectsWrongTerminationIdentity(t *testing.T) {
	controller := &recordingController{}
	service, _ := NewService(materialize.ProviderCodex, controller)
	request := validRunRequest(materialize.ProviderCodex)
	if _, err := service.Run(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	terminate := terminateFor(request)
	terminate.TargetAteomUid = "44444444-4444-4444-8444-444444444444"
	if _, err := service.Terminate(context.Background(), terminate); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("wrong termination code = %s, want FailedPrecondition", status.Code(err))
	}
	if len(controller.stops) != 0 {
		t.Fatalf("Stop calls = %d, want 0", len(controller.stops))
	}
}

func TestServiceRejectsChangedTerminationSpec(t *testing.T) {
	controller := &recordingController{}
	service, _ := NewService(materialize.ProviderCodex, controller)
	run := validRunRequest(materialize.ProviderCodex)
	if _, err := service.Run(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	terminate := terminateFor(run)
	terminate.Spec.Containers[0].Image = "registry.example/other@sha256:" + strings.Repeat("c", 64)
	if _, err := service.Terminate(context.Background(), terminate); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("changed termination spec code = %s, want FailedPrecondition", status.Code(err))
	}
	if len(controller.stops) != 0 {
		t.Fatal("changed termination spec reached Stop")
	}
}

func TestServiceSnapshotMethodsAreTruthfullyUnsupported(t *testing.T) {
	service, _ := NewService(materialize.ProviderCodex, &recordingController{})
	if _, err := service.Checkpoint(context.Background(), &ateletpb.CheckpointRequest{}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("Checkpoint code = %s", status.Code(err))
	}
	if _, err := service.Restore(context.Background(), &ateletpb.RestoreRequest{}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("Restore code = %s", status.Code(err))
	}
	if _, err := service.UploadPausedCheckpoint(context.Background(), &ateletpb.UploadPausedCheckpointRequest{}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("UploadPausedCheckpoint code = %s", status.Code(err))
	}
}

func TestActivationCannotBeFormattedOrEncodedWithPayload(t *testing.T) {
	activation, err := activationFromRun(validRunRequest(materialize.ProviderCodex), materialize.ProviderCodex)
	if err != nil {
		t.Fatal(err)
	}
	formatted := fmt.Sprintf("%+v", activation)
	if strings.Contains(formatted, "instruction") || strings.Contains(formatted, "agent-card") {
		t.Fatalf("formatted activation leaked payload: %s", formatted)
	}
	if _, err := activation.MarshalJSON(); err == nil {
		t.Fatal("MarshalJSON() unexpectedly succeeded")
	}
}

func validRunRequest(runtime materialize.Provider) *ateletpb.RunRequest {
	return &ateletpb.RunRequest{
		TargetAteomUid:         testWorkerUID,
		Atespace:               "team-a",
		ActorName:              "agent-one",
		ActorUid:               testActorUID,
		ActorTemplateNamespace: "team-a",
		ActorTemplateName:      "agent-template",
		Spec: &ateletpb.WorkloadSpec{Containers: []*ateletpb.Container{{
			Name:  "kagent",
			Image: testImage,
			Env: []*ateletpb.EnvEntry{
				{Name: configEnvironmentName, Value: string(validConfig(runtime))},
				{Name: cardEnvironmentName, Value: `{"name":"agent-card"}`},
			},
			Readyz: &ateletpb.Readyz{HttpGet: &ateletpb.HTTPGetAction{Path: "/readyz", Port: 8081}, TimeoutSeconds: 30},
		}}},
	}
}

func terminateFor(request *ateletpb.RunRequest) *ateletpb.TerminateRequest {
	return &ateletpb.TerminateRequest{
		TargetAteomUid: request.GetTargetAteomUid(), Atespace: request.GetAtespace(), ActorName: request.GetActorName(), ActorUid: request.GetActorUid(),
		ActorTemplateNamespace: request.GetActorTemplateNamespace(), ActorTemplateName: request.GetActorTemplateName(), Spec: request.GetSpec(),
	}
}

func validConfig(runtime materialize.Provider) []byte {
	provider := "OpenAI"
	if runtime == materialize.ProviderClaude {
		provider = "Anthropic"
	}
	return []byte(fmt.Sprintf(`{"version":"v2","runtime":"%s","root":{"templateName":"agent-template","model":{"provider":"%s","name":"model"}}}`, runtime, provider))
}

func validKagentCodexConfig() []byte {
	return []byte(`{"version":"v2","runtime":"codex","root":{"templateName":"agent-template","instruction":"Stay scoped.","model":{"provider":"OpenAI","name":"gpt-5.6-sol","reasoningEffort":"ultra","serviceTier":"fast"}}}`)
}
