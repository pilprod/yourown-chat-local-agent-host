package managedherder

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/agent-substrate/substrate/pkg/proto/ateletpb"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type blockingStartController struct {
	entered chan struct{}
	release chan struct{}
}

func (controller *blockingStartController) Start(context.Context, Activation) error {
	close(controller.entered)
	<-controller.release
	return nil
}

func (*blockingStartController) Stop(context.Context, Activation) error { return nil }

func TestExecutionAcceptorServesRunAndTerminatesOnChannelContext(t *testing.T) {
	controller := &recordingController{}
	service, err := NewService(materialize.ProviderCodex, controller)
	if err != nil {
		t.Fatal(err)
	}
	acceptor, err := NewExecutionAcceptor(service)
	if err != nil {
		t.Fatal(err)
	}
	clientSide, serverSide := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- acceptor(ctx, serverSide) }()
	connection, err := grpc.NewClient("passthrough:///managed-herder",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return clientSide, nil }),
	)
	if err != nil {
		t.Fatal(err)
	}
	client := ateletpb.NewAteomHerderClient(connection)
	request := validRunRequest(materialize.ProviderCodex)
	if _, err := client.Run(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Terminate(t.Context(), &ateletpb.TerminateRequest{
		TargetAteomUid: request.GetTargetAteomUid(), Atespace: request.GetAtespace(), ActorName: request.GetActorName(), ActorUid: request.GetActorUid(),
		ActorTemplateNamespace: request.GetActorTemplateNamespace(), ActorTemplateName: request.GetActorTemplateName(),
	}); err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
	cancel()
	select {
	case err := <-result:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("execution acceptor error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("execution acceptor did not stop with its logical channel")
	}
	if len(controller.starts) != 1 || len(controller.stops) != 1 {
		t.Fatalf("controller Start/Stop calls = %d/%d", len(controller.starts), len(controller.stops))
	}
}

func TestExecutionAcceptorBoundsGRPCMessages(t *testing.T) {
	service, _ := NewService(materialize.ProviderCodex, &recordingController{})
	acceptor, _ := NewExecutionAcceptor(service)
	clientSide, serverSide := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- acceptor(ctx, serverSide) }()
	connection, err := grpc.NewClient("passthrough:///managed-herder",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return clientSide, nil }),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	request := validRunRequest(materialize.ProviderCodex)
	request.Spec.Containers[0].Env[0].Value = strings.Repeat("x", maximumHerderMessageBytes)
	if _, err := ateletpb.NewAteomHerderClient(connection).Run(t.Context(), request); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("oversized Herder Run error = %v, want ResourceExhausted", err)
	}
	_ = connection.Close()
	cancel()
	select {
	case err := <-result:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("execution acceptor error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("execution acceptor did not stop after oversized request")
	}
}

func TestExecutionAcceptorWaitsForLifecycleHandlerBeforeReturning(t *testing.T) {
	controller := &blockingStartController{entered: make(chan struct{}), release: make(chan struct{})}
	service, err := NewService(materialize.ProviderCodex, controller)
	if err != nil {
		t.Fatal(err)
	}
	acceptor, err := NewExecutionAcceptor(service)
	if err != nil {
		t.Fatal(err)
	}
	clientSide, serverSide := net.Pipe()
	channelCtx, cancelChannel := context.WithCancel(context.Background())
	acceptorResult := make(chan error, 1)
	go func() { acceptorResult <- acceptor(channelCtx, serverSide) }()
	connection, err := grpc.NewClient("passthrough:///managed-herder",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return clientSide, nil }),
	)
	if err != nil {
		t.Fatal(err)
	}
	clientResult := make(chan error, 1)
	go func() {
		_, runErr := ateletpb.NewAteomHerderClient(connection).Run(context.Background(), validRunRequest(materialize.ProviderCodex))
		clientResult <- runErr
	}()
	select {
	case <-controller.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Run handler did not enter controller.Start")
	}

	cancelChannel()
	select {
	case err := <-acceptorResult:
		t.Fatalf("acceptor returned before lifecycle handler: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(controller.release)
	select {
	case err := <-acceptorResult:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("execution acceptor error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("execution acceptor did not return after lifecycle handler")
	}
	_ = connection.Close()
	select {
	case <-clientResult:
	case <-time.After(5 * time.Second):
		t.Fatal("Run RPC did not return after channel shutdown")
	}
}
