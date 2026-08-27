package managedherder

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/agent-substrate/substrate/pkg/proto/ateletpb"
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
	mu         sync.Mutex
	starts     []Activation
	stops      []Activation
	startError error
	stopError  error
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
	if len(controller.starts) != 1 {
		t.Fatalf("Start calls = %d, want 1", len(controller.starts))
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
