package managedruntime

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedherder"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedtransport"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
)

type testRoutedRuntime struct {
	route runtimeRoute
	stop  func(context.Context) error
}

func (runtime *testRoutedRuntime) Stop(ctx context.Context) error {
	if runtime.stop != nil {
		return runtime.stop(ctx)
	}
	return nil
}

func (runtime *testRoutedRuntime) Route() runtimeRoute { return runtime.route }

type sequenceLauncher struct {
	mu        sync.Mutex
	instances []runtimeInstance
}

func (launcher *sequenceLauncher) Start(context.Context, managedherder.Activation) (runtimeInstance, error) {
	launcher.mu.Lock()
	defer launcher.mu.Unlock()
	if len(launcher.instances) == 0 {
		return nil, errors.New("no test runtime")
	}
	instance := launcher.instances[0]
	launcher.instances = launcher.instances[1:]
	return instance, nil
}

func TestSlotControllerDialsExactRuntimeWithTransportTokenAndPreservesCloseWrite(t *testing.T) {
	launchTokens := nativeLaunchTokens{readiness: strings.Repeat("a", 64), transport: strings.Repeat("b", 64)}
	raw, wrapped := newAuthenticatedTestListener(t, launchTokens.transport)
	serverResult := make(chan string, 1)
	go func() {
		connection, err := wrapped.Accept()
		if err != nil {
			serverResult <- "accept failed"
			return
		}
		defer connection.Close()
		request, err := io.ReadAll(connection)
		if err != nil {
			serverResult <- "read failed"
			return
		}
		if _, err := connection.Write([]byte("pong")); err != nil {
			serverResult <- "write failed"
			return
		}
		serverResult <- string(request)
	}()

	config := nativeConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	instance := &testRoutedRuntime{route: runtimeRoute{
		slotID: config.SlotID, generation: config.Generation, activation: activation.Digest(),
		endpoint: "http://" + raw.Addr().String() + readinessPath, transportToken: launchTokens.transport,
	}}
	controller := newTestControllerWithLauncher(t, config, &fixedLauncher{instance: instance})
	if err := controller.Start(t.Context(), activation); err != nil {
		t.Fatal(err)
	}
	connection, err := controller.DialActorRuntime(t.Context(), config.SlotID)
	if err != nil {
		t.Fatalf("DialActorRuntime() = %v", err)
	}
	tcp, ok := connection.(*net.TCPConn)
	if !ok {
		_ = connection.Close()
		t.Fatalf("DialActorRuntime() connection type = %T, want *net.TCPConn", connection)
	}
	if _, err := tcp.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	if err := tcp.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite() = %v", err)
	}
	response, err := io.ReadAll(tcp)
	_ = tcp.Close()
	if err != nil || string(response) != "pong" {
		t.Fatalf("runtime response = %q, %v", response, err)
	}
	if request := <-serverResult; request != "ping" {
		t.Fatalf("runtime application bytes = %q, want ping", request)
	}
}

func TestSlotControllerKagentRouteRequiresV2ServerProofBeforeActorBytes(t *testing.T) {
	transportToken := strings.Repeat("b", 64)
	raw, wrapped := newMutuallyAuthenticatedTestListener(t, transportToken)
	serverResult := make(chan string, 1)
	go func() {
		connection, err := wrapped.Accept()
		if err != nil {
			serverResult <- "accept failed"
			return
		}
		defer connection.Close()
		request, err := io.ReadAll(connection)
		if err != nil {
			serverResult <- "read failed"
			return
		}
		if _, err := connection.Write([]byte("pong")); err != nil {
			serverResult <- "write failed"
			return
		}
		serverResult <- string(request)
	}()

	config := kagentNativeConfigForTest(t)
	activation := captureActivationWithContract(
		t, materialize.ProviderCodex, managedruntimecontract.KagentCodexV1,
		testActorUID, testImage, validKagentCodexConfigJSON(), 0, 0,
	)
	instance := &testRoutedRuntime{route: runtimeRoute{
		slotID: config.SlotID, generation: config.Generation, activation: activation.Digest(),
		endpoint: "http://" + raw.Addr().String() + readinessPath, transportToken: transportToken,
		protocol: managedtransport.ProtocolV2,
	}}
	controller := newTestControllerWithLauncher(t, config, &fixedLauncher{instance: instance})
	if err := controller.Start(t.Context(), activation); err != nil {
		t.Fatal(err)
	}
	connection, err := controller.DialActorRuntime(t.Context(), config.SlotID)
	if err != nil {
		t.Fatalf("DialActorRuntime() = %v", err)
	}
	tcp, ok := connection.(*net.TCPConn)
	if !ok {
		_ = connection.Close()
		t.Fatalf("DialActorRuntime() connection type = %T, want *net.TCPConn", connection)
	}
	if _, err := tcp.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	if err := tcp.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite() = %v", err)
	}
	response, err := io.ReadAll(tcp)
	_ = tcp.Close()
	if err != nil || string(response) != "pong" {
		t.Fatalf("runtime response = %q, %v", response, err)
	}
	if request := <-serverResult; request != "ping" {
		t.Fatalf("runtime application bytes = %q, want ping", request)
	}
}

func TestSlotControllerKagentRouteRejectsLegacyProtocolBeforeDial(t *testing.T) {
	config := kagentNativeConfigForTest(t)
	activation := captureActivationWithContract(
		t, materialize.ProviderCodex, managedruntimecontract.KagentCodexV1,
		testActorUID, testImage, validKagentCodexConfigJSON(), 0, 0,
	)
	instance := &testRoutedRuntime{route: runtimeRoute{
		slotID: config.SlotID, generation: config.Generation, activation: activation.Digest(),
		endpoint:       "http://127.0.0.1:18081" + readinessPath,
		transportToken: strings.Repeat("b", 64), protocol: managedtransport.ProtocolV1,
	}}
	controller := newTestControllerWithLauncher(t, config, &fixedLauncher{instance: instance})
	if err := controller.Start(t.Context(), activation); err != nil {
		t.Fatal(err)
	}
	var dials atomic.Int32
	controller.dialContext = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("must not dial")
	}
	if connection, err := controller.DialActorRuntime(t.Context(), config.SlotID); connection != nil || !errors.Is(err, ErrActorRuntimeUnavailable) {
		t.Fatalf("DialActorRuntime(v1 kagent route) = %v, %v", connection, err)
	}
	if dials.Load() != 0 {
		t.Fatalf("invalid kagent protocol performed %d dials", dials.Load())
	}
}

func TestSlotControllerDialFailsClosedWithoutNetworkForInactiveLifecycleStates(t *testing.T) {
	config := nativeConfigForTest(t)
	activation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	instance := &testRoutedRuntime{route: runtimeRoute{
		slotID: config.SlotID, generation: config.Generation, activation: activation.Digest(),
		endpoint: "http://127.0.0.1:8081" + readinessPath, transportToken: strings.Repeat("a", 64),
	}}
	controller := newTestControllerWithLauncher(t, config, &fixedLauncher{instance: instance})
	var dials atomic.Int32
	controller.dialContext = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("must not dial")
	}
	assertUnavailable := func(name, slot string) {
		t.Helper()
		if connection, err := controller.DialActorRuntime(t.Context(), slot); connection != nil || !errors.Is(err, ErrActorRuntimeUnavailable) {
			t.Fatalf("%s DialActorRuntime() = %v, %v", name, connection, err)
		}
	}

	assertUnavailable("absent", config.SlotID)
	assertUnavailable("wrong slot", "other-slot")
	if err := controller.Start(t.Context(), activation); err != nil {
		t.Fatal(err)
	}
	controller.mu.Lock()
	controller.operation = &operation{kind: operationStart, key: activation.Digest(), done: make(chan struct{})}
	controller.mu.Unlock()
	assertUnavailable("starting", config.SlotID)
	controller.mu.Lock()
	controller.operation = &operation{kind: operationStop, key: activation.Digest(), done: make(chan struct{})}
	controller.mu.Unlock()
	assertUnavailable("stopping", config.SlotID)
	controller.mu.Lock()
	controller.operation = nil
	controller.active.stopErr = ErrLifecycleUnknown
	controller.mu.Unlock()
	assertUnavailable("unhealthy", config.SlotID)
	controller.mu.Lock()
	controller.active.stopErr = nil
	controller.draining = true
	controller.mu.Unlock()
	assertUnavailable("draining", config.SlotID)
	if dials.Load() != 0 {
		t.Fatalf("inactive lifecycle states performed %d network dials", dials.Load())
	}
}

func TestSlotControllerDialDoesNotReconnectAcrossReplacement(t *testing.T) {
	oldToken := strings.Repeat("a", 64)
	oldRaw, oldWrapped := newAuthenticatedTestListener(t, oldToken)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		connection, err := oldWrapped.Accept()
		if err != nil {
			return
		}
		defer connection.Close()
		_, _ = io.Copy(io.Discard, connection)
	}()

	config := nativeConfigForTest(t)
	firstActivation := captureActivation(t, materialize.ProviderCodex, testActorUID, testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	secondActivation := captureActivation(t, materialize.ProviderCodex, "33333333-3333-4333-8333-333333333333", testImage, validConfigJSON(materialize.ProviderCodex), 0, 0)
	first := &testRoutedRuntime{route: runtimeRoute{
		slotID: config.SlotID, generation: config.Generation, activation: firstActivation.Digest(),
		endpoint: "http://" + oldRaw.Addr().String() + readinessPath, transportToken: oldToken,
	}}
	second := &testRoutedRuntime{route: runtimeRoute{
		slotID: config.SlotID, generation: config.Generation, activation: secondActivation.Digest(),
		endpoint: "http://127.0.0.1:65534" + readinessPath, transportToken: strings.Repeat("b", 64),
	}}
	controller := newTestControllerWithLauncher(t, config, &sequenceLauncher{instances: []runtimeInstance{first, second}})
	if err := controller.Start(t.Context(), firstActivation); err != nil {
		t.Fatal(err)
	}
	dialed := make(chan struct{})
	release := make(chan struct{})
	var dialCount atomic.Int32
	controller.dialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialCount.Add(1)
		connection, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		close(dialed)
		select {
		case <-release:
			return connection, nil
		case <-ctx.Done():
			_ = connection.Close()
			return nil, ctx.Err()
		}
	}
	result := make(chan error, 1)
	go func() {
		connection, err := controller.DialActorRuntime(context.Background(), config.SlotID)
		if connection != nil {
			_ = connection.Close()
		}
		result <- err
	}()
	<-dialed
	if err := controller.Stop(t.Context(), firstActivation); err != nil {
		t.Fatal(err)
	}
	if err := controller.Start(t.Context(), secondActivation); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-result; !errors.Is(err, ErrActorRuntimeUnavailable) {
		t.Fatalf("replacement-raced DialActorRuntime() = %v", err)
	}
	if dialCount.Load() != 1 {
		t.Fatalf("replacement-raced dial count = %d, want 1", dialCount.Load())
	}
	select {
	case <-serverDone:
	case <-time.After(time.Second):
		t.Fatal("old activation connection was not closed")
	}
}

func newAuthenticatedTestListener(t *testing.T, token string) (net.Listener, net.Listener) {
	t.Helper()
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := managedtransport.WrapListener(raw, token)
	if err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wrapped.Close() })
	return raw, wrapped
}

func newMutuallyAuthenticatedTestListener(t *testing.T, token string) (net.Listener, net.Listener) {
	t.Helper()
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := managedtransport.WrapListenerV2(raw, token)
	if err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wrapped.Close() })
	return raw, wrapped
}
