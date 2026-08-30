package substrateclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-substrate/substrate/pkg/proto/externalproviderpb"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

const sessionTestCredential = "c2Vzc2lvbl9jcmVkZW50aWFs"

type scriptedBroker struct {
	externalproviderpb.UnimplementedExternalProviderBrokerServer
	script  func(grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error
	results chan error
}

func (broker *scriptedBroker) Connect(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
	err := broker.script(stream)
	broker.results <- err
	return err
}

func startScriptedBroker(
	t *testing.T,
	script func(grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error,
) (externalproviderpb.ExternalProviderBrokerClient, <-chan error, func()) {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	results := make(chan error, 1)
	externalproviderpb.RegisterExternalProviderBrokerServer(server, &scriptedBroker{script: script, results: results})
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = server.Serve(listener)
	}()
	connection, err := grpc.NewClient(
		"passthrough:///session-test",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDisableRetry(),
	)
	if err != nil {
		server.Stop()
		<-serveDone
		t.Fatalf("grpc.NewClient() error = %v", err)
	}
	cleanup := func() {
		_ = connection.Close()
		server.Stop()
		_ = listener.Close()
		<-serveDone
	}
	return externalproviderpb.NewExternalProviderBrokerClient(connection), results, cleanup
}

func newSessionInputs(t *testing.T, slotIDs ...string) (*managed.SessionGrant, managed.ConnectAdvertisement) {
	t.Helper()
	policy := managed.SlotCapabilityPolicy{
		Version: managed.SlotCapabilityPolicyVersionV1,
		Digest:  testPolicyDigest,
		Profiles: []managed.SlotCapabilityProfile{{
			ID:       "default",
			MaxSlots: uint32(len(slotIDs)),
		}},
	}
	grant, err := managed.NewSessionGrant([]byte(sessionTestCredential), time.Now().Add(5*time.Minute), policy)
	if err != nil {
		t.Fatalf("managed.NewSessionGrant() error = %v", err)
	}
	advertisement := managed.ConnectAdvertisement{PolicyDigest: testPolicyDigest, Slots: make([]managed.AdvertisedSlot, len(slotIDs))}
	for index, slotID := range slotIDs {
		advertisement.Slots[index] = managed.AdvertisedSlot{SlotID: slotID, SlotProfileID: "default"}
	}
	return &grant, advertisement
}

func blockingAcceptors(slotIDs ...string) map[string]ExecutionAcceptor {
	acceptors := make(map[string]ExecutionAcceptor, len(slotIDs))
	for _, slotID := range slotIDs {
		acceptors[slotID] = func(ctx context.Context, _ net.Conn) error {
			<-ctx.Done()
			return nil
		}
	}
	return acceptors
}

func receiveHello(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) (*externalproviderpb.ClientFrame, error) {
	frame, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	if frame.GetSessionGeneration() != 0 || frame.GetHello() == nil {
		return nil, fmt.Errorf("first client frame was not zero-generation Hello")
	}
	return frame, nil
}

func sendReady(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame], generation uint64, maxOpen, maxData uint32) error {
	return stream.Send(&externalproviderpb.ServerFrame{
		SessionGeneration: generation,
		Frame: &externalproviderpb.ServerFrame_Ready{Ready: &externalproviderpb.ConnectReady{
			MaxOpenChannels: maxOpen,
			MaxDataBytes:    maxData,
		}},
	})
}

func sendServerOpen(
	stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame],
	generation, channelID uint64,
	kind externalproviderpb.ChannelKind,
	slotID string,
) error {
	return stream.Send(&externalproviderpb.ServerFrame{
		SessionGeneration: generation,
		Frame: &externalproviderpb.ServerFrame_Open{Open: &externalproviderpb.OpenChannel{
			ChannelId: channelID,
			Kind:      kind,
			SlotId:    slotID,
		}},
	})
}

func waitTestResult[T any](t *testing.T, result <-chan T) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(5 * time.Second):
		var zero T
		t.Fatal("timed out waiting for test result")
		return zero
	}
}

func TestRunSessionAuthenticatesSortsHelloAndBridgesExecutionConn(t *testing.T) {
	verified := make(chan struct{})
	rpc, scriptResults, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
		incoming, _ := metadata.FromIncomingContext(stream.Context())
		if got := incoming.Get(authorizationMetadataKey); len(got) != 1 || got[0] != "Bearer "+sessionTestCredential {
			return fmt.Errorf("authorization metadata did not contain exactly one session credential")
		}
		helloFrame, err := receiveHello(stream)
		if err != nil {
			return err
		}
		hello := helloFrame.GetHello()
		if hello.GetRegistrationUid() != testRegistration || hello.GetProtocolVersion() != externalProviderProtocolVersion || hello.GetSlotPolicyDigest() != testPolicyDigest {
			return fmt.Errorf("Hello identity, protocol, or policy was invalid")
		}
		if len(hello.GetSlots()) != 2 || hello.GetSlots()[0].GetSlotId() != "slot-a" || hello.GetSlots()[1].GetSlotId() != "slot-b" {
			return fmt.Errorf("Hello slots were not sorted")
		}
		for _, slot := range hello.GetSlots() {
			if slot.GetProfileId() != "default" || slot.GetSandboxClass() != "" || len(slot.GetLabels()) != 0 || slot.GetCapacity() != nil {
				return fmt.Errorf("Hello contained client-owned scheduling authority")
			}
		}
		if strings.Contains(helloFrame.String(), sessionTestCredential) {
			return fmt.Errorf("Hello contained the session credential")
		}
		if err := sendReady(stream, 9, 4, 4); err != nil {
			return err
		}
		if err := sendServerOpen(stream, 9, 2, externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC, "slot-a"); err != nil {
			return err
		}
		ack, err := stream.Recv()
		if err != nil {
			return err
		}
		if ack.GetSessionGeneration() != 9 || ack.GetOpenAck().GetChannelId() != 2 || !ack.GetOpenAck().GetAccepted() || ack.GetOpenAck().GetErrorMessage() != "" {
			return fmt.Errorf("execution OpenAck was invalid")
		}
		if err := stream.Send(&externalproviderpb.ServerFrame{
			SessionGeneration: 9,
			Frame:             &externalproviderpb.ServerFrame_Data{Data: &externalproviderpb.ChannelData{ChannelId: 2, Data: []byte("ping")}},
		}); err != nil {
			return err
		}
		if err := stream.Send(&externalproviderpb.ServerFrame{
			SessionGeneration: 9,
			Frame:             &externalproviderpb.ServerFrame_HalfClose{HalfClose: &externalproviderpb.HalfCloseChannel{ChannelId: 2}},
		}); err != nil {
			return err
		}
		var returned bytes.Buffer
		halfClosed := false
		for returned.Len() < 10 || !halfClosed {
			frame, err := stream.Recv()
			if err != nil {
				return err
			}
			if frame.GetSessionGeneration() != 9 {
				return fmt.Errorf("client frame generation mismatch")
			}
			switch {
			case frame.GetData() != nil:
				if frame.GetData().GetChannelId() != 2 || len(frame.GetData().GetData()) == 0 || len(frame.GetData().GetData()) > 4 {
					return fmt.Errorf("client Data frame violated max_data_bytes")
				}
				_, _ = returned.Write(frame.GetData().GetData())
			case frame.GetHalfClose() != nil:
				if frame.GetHalfClose().GetChannelId() != 2 || halfClosed {
					return fmt.Errorf("client HalfClose was invalid")
				}
				halfClosed = true
			default:
				return fmt.Errorf("unexpected client frame during execution stream")
			}
		}
		if returned.String() != "abcdefghij" {
			return fmt.Errorf("execution payload = %q", returned.String())
		}
		close(verified)
		<-stream.Context().Done()
		return nil
	})
	defer cleanup()

	grant, advertisement := newSessionInputs(t, "slot-b", "slot-a")
	acceptorResult := make(chan error, 1)
	acceptors := blockingAcceptors("slot-b", "slot-a")
	acceptors["slot-a"] = func(callbackContext context.Context, connection net.Conn) error {
		if outgoing, _ := metadata.FromOutgoingContext(callbackContext); len(outgoing.Get(authorizationMetadataKey)) != 0 {
			err := fmt.Errorf("execution callback context inherited authorization metadata")
			acceptorResult <- err
			return err
		}
		payload, err := io.ReadAll(connection)
		if err != nil {
			acceptorResult <- err
			return err
		}
		if string(payload) != "ping" {
			err := fmt.Errorf("execution input = %q", payload)
			acceptorResult <- err
			return err
		}
		if _, err := connection.Write([]byte("abcdefghij")); err != nil {
			acceptorResult <- err
			return err
		}
		closeWriter, ok := connection.(interface{ CloseWrite() error })
		if !ok {
			err := fmt.Errorf("execution conn does not implement CloseWrite")
			acceptorResult <- err
			return err
		}
		err = closeWriter.CloseWrite()
		acceptorResult <- err
		return err
	}

	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(context.Background(), metadata.Pairs(authorizationMetadataKey, "Bearer caller-value")))
	result := make(chan error, 1)
	go func() {
		result <- RunSession(ctx, rpc, testRegistration, grant, advertisement, acceptors)
	}()
	if err := waitTestResult(t, acceptorResult); err != nil {
		t.Fatalf("execution acceptor error = %v", err)
	}
	waitTestResult(t, verified)
	cancel()
	if err := waitTestResult(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSession() error = %v, want context.Canceled", err)
	}
	if err := waitTestResult(t, scriptResults); err != nil {
		t.Fatalf("broker script error = %v", err)
	}
	if _, ok := grant.Credential(); ok {
		t.Fatal("RunSession() did not destroy the consumed session grant")
	}
}

func TestRunSessionRejectsActorIngressAndAnswersHeartbeat(t *testing.T) {
	verified := make(chan struct{})
	rpc, scriptResults, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
		if _, err := receiveHello(stream); err != nil {
			return err
		}
		if err := sendReady(stream, 3, 2, 1024); err != nil {
			return err
		}
		if err := sendServerOpen(stream, 3, 2, externalproviderpb.ChannelKind_CHANNEL_KIND_ACTOR_INGRESS, "slot-a"); err != nil {
			return err
		}
		ack, err := stream.Recv()
		if err != nil {
			return err
		}
		if ack.GetOpenAck().GetChannelId() != 2 || ack.GetOpenAck().GetAccepted() || ack.GetOpenAck().GetErrorMessage() == "" {
			return fmt.Errorf("ACTOR_INGRESS was not cleanly rejected")
		}
		if err := stream.Send(&externalproviderpb.ServerFrame{
			SessionGeneration: 3,
			Frame:             &externalproviderpb.ServerFrame_Heartbeat{Heartbeat: &externalproviderpb.Heartbeat{Nonce: 44}},
		}); err != nil {
			return err
		}
		heartbeat, err := stream.Recv()
		if err != nil {
			return err
		}
		if heartbeat.GetHeartbeat().GetNonce() != 44 || !heartbeat.GetHeartbeat().GetAcknowledgement() {
			return fmt.Errorf("heartbeat acknowledgement was invalid")
		}
		close(verified)
		<-stream.Context().Done()
		return nil
	})
	defer cleanup()
	grant, advertisement := newSessionInputs(t, "slot-a")
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- RunSession(ctx, rpc, testRegistration, grant, advertisement, blockingAcceptors("slot-a"))
	}()
	waitTestResult(t, verified)
	cancel()
	if err := waitTestResult(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSession() error = %v, want context.Canceled", err)
	}
	if err := waitTestResult(t, scriptResults); err != nil {
		t.Fatalf("broker script error = %v", err)
	}
}

func TestRunSessionAcceptsActorIngressAndKeepsSessionUsable(t *testing.T) {
	verified := make(chan struct{})
	rpc, scriptResults, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
		if _, err := receiveHello(stream); err != nil {
			return err
		}
		if err := sendReady(stream, 4, 2, 1024); err != nil {
			return err
		}
		if err := sendServerOpen(stream, 4, 2, externalproviderpb.ChannelKind_CHANNEL_KIND_ACTOR_INGRESS, "slot-a"); err != nil {
			return err
		}
		ack, err := stream.Recv()
		if err != nil || !ack.GetOpenAck().GetAccepted() || ack.GetOpenAck().GetChannelId() != 2 || ack.GetOpenAck().GetErrorMessage() != "" {
			return fmt.Errorf("ACTOR_INGRESS was not accepted: %v", err)
		}
		if err := stream.Send(&externalproviderpb.ServerFrame{
			SessionGeneration: 4,
			Frame: &externalproviderpb.ServerFrame_Data{Data: &externalproviderpb.ChannelData{
				ChannelId: 2, Data: []byte("ping"),
			}},
		}); err != nil {
			return err
		}
		if err := stream.Send(&externalproviderpb.ServerFrame{
			SessionGeneration: 4,
			Frame:             &externalproviderpb.ServerFrame_HalfClose{HalfClose: &externalproviderpb.HalfCloseChannel{ChannelId: 2}},
		}); err != nil {
			return err
		}
		response, err := stream.Recv()
		if err != nil || response.GetData().GetChannelId() != 2 || string(response.GetData().GetData()) != "pong" {
			return fmt.Errorf("Actor ingress response was invalid: %v", err)
		}
		halfClose, err := stream.Recv()
		if err != nil || halfClose.GetHalfClose().GetChannelId() != 2 {
			return fmt.Errorf("Actor ingress half-close was invalid: %v", err)
		}
		if err := stream.Send(&externalproviderpb.ServerFrame{
			SessionGeneration: 4,
			Frame:             &externalproviderpb.ServerFrame_Heartbeat{Heartbeat: &externalproviderpb.Heartbeat{Nonce: 45}},
		}); err != nil {
			return err
		}
		heartbeat, err := stream.Recv()
		if err != nil || heartbeat.GetHeartbeat().GetNonce() != 45 || !heartbeat.GetHeartbeat().GetAcknowledgement() {
			return fmt.Errorf("session did not remain usable after Actor ingress: %v", err)
		}
		close(verified)
		<-stream.Context().Done()
		return nil
	})
	defer cleanup()

	grant, advertisement := newSessionInputs(t, "slot-a")
	ingressResult := make(chan error, 1)
	acceptors := SessionAcceptors{
		ExecutionGRPC: blockingAcceptors("slot-a"),
		ActorIngress: map[string]ActorIngressAcceptor{"slot-a": func(callbackContext context.Context, connection net.Conn) error {
			if outgoing, _ := metadata.FromOutgoingContext(callbackContext); len(outgoing.Get(authorizationMetadataKey)) != 0 {
				err := fmt.Errorf("Actor ingress callback inherited authorization metadata")
				ingressResult <- err
				return err
			}
			payload, err := io.ReadAll(connection)
			if err == nil && string(payload) != "ping" {
				err = fmt.Errorf("Actor ingress payload = %q", payload)
			}
			if err == nil {
				_, err = connection.Write([]byte("pong"))
			}
			if err == nil {
				closeWriter, ok := connection.(interface{ CloseWrite() error })
				if !ok {
					err = fmt.Errorf("Actor ingress connection does not implement CloseWrite")
				} else {
					err = closeWriter.CloseWrite()
				}
			}
			ingressResult <- err
			return err
		}},
	}
	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(context.Background(), metadata.Pairs(authorizationMetadataKey, "Bearer caller-value")))
	result := make(chan error, 1)
	go func() {
		result <- RunSessionWithAcceptors(ctx, rpc, testRegistration, grant, advertisement, acceptors)
	}()
	if err := waitTestResult(t, ingressResult); err != nil {
		t.Fatalf("Actor ingress acceptor error = %v", err)
	}
	waitTestResult(t, verified)
	cancel()
	if err := waitTestResult(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSessionWithAcceptors() error = %v, want context.Canceled", err)
	}
	if err := waitTestResult(t, scriptResults); err != nil {
		t.Fatalf("broker script error = %v", err)
	}
}

func TestRunSessionBindingFactoryUsesReadyGenerationAndCleansAfterChannels(t *testing.T) {
	readyGate := make(chan struct{})
	brokerOpened := make(chan struct{})
	rpc, scriptResults, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
		if _, err := receiveHello(stream); err != nil {
			return err
		}
		<-readyGate
		if err := sendReady(stream, 77, 2, 1024); err != nil {
			return err
		}
		if err := sendServerOpen(stream, 77, 2, externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC, "slot-a"); err != nil {
			return err
		}
		ack, err := stream.Recv()
		if err != nil || !ack.GetOpenAck().GetAccepted() {
			return fmt.Errorf("post-Ready execution channel was not accepted: %v", err)
		}
		close(brokerOpened)
		<-stream.Context().Done()
		return nil
	})
	defer cleanup()

	grant, advertisement := newSessionInputs(t, "slot-a")
	factoryCalled := make(chan struct{})
	acceptorDone := make(chan struct{})
	shutdownCalled := make(chan struct{})
	var acceptorOnce sync.Once
	factory := func(factoryContext context.Context, generation uint64, _ ActorEgressDialer) (SessionBinding, error) {
		if generation != 77 {
			return SessionBinding{}, fmt.Errorf("factory generation = %d", generation)
		}
		if outgoing, _ := metadata.FromOutgoingContext(factoryContext); len(outgoing.Get(authorizationMetadataKey)) != 0 {
			return SessionBinding{}, fmt.Errorf("factory inherited Connect authorization")
		}
		close(factoryCalled)
		blocking := func(ctx context.Context, _ net.Conn) error {
			<-ctx.Done()
			acceptorOnce.Do(func() { close(acceptorDone) })
			return nil
		}
		return SessionBinding{
			Acceptors: SessionAcceptors{
				ExecutionGRPC: map[string]ExecutionAcceptor{"slot-a": blocking},
				ActorIngress:  map[string]ActorIngressAcceptor{"slot-a": blocking},
			},
			Shutdown: func(context.Context) error {
				select {
				case <-acceptorDone:
					close(shutdownCalled)
					return nil
				default:
					return fmt.Errorf("binding shutdown ran before logical channels closed")
				}
			},
		}, nil
	}
	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(context.Background(), metadata.Pairs(authorizationMetadataKey, "Bearer caller-value")))
	result := make(chan error, 1)
	go func() {
		result <- RunSessionWithBindingFactory(ctx, rpc, testRegistration, grant, advertisement, factory)
	}()
	select {
	case <-factoryCalled:
		t.Fatal("binding factory ran before Broker Ready")
	default:
	}
	close(readyGate)
	waitTestResult(t, factoryCalled)
	waitTestResult(t, brokerOpened)
	cancel()
	if err := waitTestResult(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSessionWithBindingFactory() error = %v, want context.Canceled", err)
	}
	waitTestResult(t, shutdownCalled)
	if err := waitTestResult(t, scriptResults); err != nil {
		t.Fatalf("broker script error = %v", err)
	}
}

func TestRunSessionBindingFactoryValidatesAndAlwaysCleans(t *testing.T) {
	for _, test := range []struct {
		name       string
		factoryErr error
		cleanupErr error
		want       error
	}{
		{name: "invalid acceptors", want: nil},
		{name: "factory failure", factoryErr: errors.New("private local path"), want: ErrSessionBinding},
		{name: "cleanup failure", cleanupErr: errors.New("private cleanup detail"), want: ErrSessionCleanup},
	} {
		t.Run(test.name, func(t *testing.T) {
			rpc, scriptResults, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
				if _, err := receiveHello(stream); err != nil {
					return err
				}
				if err := sendReady(stream, 5, 1, 1024); err != nil {
					return err
				}
				<-stream.Context().Done()
				return nil
			})
			defer cleanup()
			grant, advertisement := newSessionInputs(t, "slot-a")
			shutdowns := 0
			factory := func(context.Context, uint64, ActorEgressDialer) (SessionBinding, error) {
				return SessionBinding{
					Acceptors: SessionAcceptors{},
					Shutdown: func(context.Context) error {
						shutdowns++
						return test.cleanupErr
					},
				}, test.factoryErr
			}
			err := RunSessionWithBindingFactory(context.Background(), rpc, testRegistration, grant, advertisement, factory)
			if test.want != nil {
				if !errors.Is(err, test.want) {
					t.Fatalf("RunSessionWithBindingFactory() error = %v, want %v", err, test.want)
				}
			} else if err == nil || !strings.Contains(err.Error(), "acceptors must exactly match") {
				t.Fatalf("RunSessionWithBindingFactory() error = %v, want exact acceptor validation", err)
			}
			if strings.Contains(fmt.Sprint(err), "private") {
				t.Fatalf("session error leaked local detail: %v", err)
			}
			if shutdowns != 1 {
				t.Fatalf("binding shutdown calls = %d, want 1", shutdowns)
			}
			if scriptErr := waitTestResult(t, scriptResults); scriptErr != nil {
				t.Fatalf("broker script error = %v", scriptErr)
			}
		})
	}
}

func TestPrepareSessionRequiresExactActorIngressAcceptors(t *testing.T) {
	for _, ingress := range []map[string]ActorIngressAcceptor{
		nil,
		{"slot-a": func(context.Context, net.Conn) error { return nil }},
	} {
		grant, advertisement := newSessionInputs(t, "slot-a", "slot-b")
		_, err := prepareSessionWithAcceptors(testRegistration, grant, advertisement, SessionAcceptors{
			ExecutionGRPC: blockingAcceptors("slot-a", "slot-b"),
			ActorIngress:  ingress,
		})
		if err == nil || !strings.Contains(err.Error(), "Actor ingress acceptors") {
			t.Fatalf("prepareSessionWithAcceptors() error = %v, want exact Actor ingress set rejection", err)
		}
	}
}

func TestRunSessionRejectsInvalidReadyAndPostReadyFrames(t *testing.T) {
	tests := []struct {
		name  string
		first *externalproviderpb.ServerFrame
		later *externalproviderpb.ServerFrame
	}{
		{
			name: "zero Ready generation",
			first: &externalproviderpb.ServerFrame{Frame: &externalproviderpb.ServerFrame_Ready{Ready: &externalproviderpb.ConnectReady{
				MaxOpenChannels: 1,
				MaxDataBytes:    1,
			}}},
		},
		{
			name:  "wrong first member",
			first: &externalproviderpb.ServerFrame{SessionGeneration: 1, Frame: &externalproviderpb.ServerFrame_Heartbeat{Heartbeat: &externalproviderpb.Heartbeat{Nonce: 1}}},
		},
		{
			name: "invalid Ready max data",
			first: &externalproviderpb.ServerFrame{SessionGeneration: 1, Frame: &externalproviderpb.ServerFrame_Ready{Ready: &externalproviderpb.ConnectReady{
				MaxOpenChannels: 1,
				MaxDataBytes:    maximumReadyDataBytes + 1,
			}}},
		},
		{
			name:  "generation mismatch",
			later: &externalproviderpb.ServerFrame{SessionGeneration: 8, Frame: &externalproviderpb.ServerFrame_Heartbeat{Heartbeat: &externalproviderpb.Heartbeat{Nonce: 1}}},
		},
		{
			name: "odd server channel",
			later: &externalproviderpb.ServerFrame{SessionGeneration: 7, Frame: &externalproviderpb.ServerFrame_Open{Open: &externalproviderpb.OpenChannel{
				ChannelId: 1,
				Kind:      externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC,
				SlotId:    "slot-a",
			}}},
		},
		{
			name: "unknown slot",
			later: &externalproviderpb.ServerFrame{SessionGeneration: 7, Frame: &externalproviderpb.ServerFrame_Open{Open: &externalproviderpb.OpenChannel{
				ChannelId: 2,
				Kind:      externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC,
				SlotId:    "slot-unknown",
			}}},
		},
		{
			name: "invalid opener kind",
			later: &externalproviderpb.ServerFrame{SessionGeneration: 7, Frame: &externalproviderpb.ServerFrame_Open{Open: &externalproviderpb.OpenChannel{
				ChannelId: 2,
				Kind:      externalproviderpb.ChannelKind_CHANNEL_KIND_ACTOR_EGRESS,
				SlotId:    "slot-a",
			}}},
		},
		{
			name:  "data before accepted open",
			later: &externalproviderpb.ServerFrame{SessionGeneration: 7, Frame: &externalproviderpb.ServerFrame_Data{Data: &externalproviderpb.ChannelData{ChannelId: 2, Data: []byte("x")}}},
		},
		{
			name:  "unsolicited OpenAck",
			later: &externalproviderpb.ServerFrame{SessionGeneration: 7, Frame: &externalproviderpb.ServerFrame_OpenAck{OpenAck: &externalproviderpb.OpenChannelAck{ChannelId: 1, Accepted: true}}},
		},
		{
			name:  "unsolicited heartbeat ack",
			later: &externalproviderpb.ServerFrame{SessionGeneration: 7, Frame: &externalproviderpb.ServerFrame_Heartbeat{Heartbeat: &externalproviderpb.Heartbeat{Nonce: 1, Acknowledgement: true}}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rpc, _, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
				if _, err := receiveHello(stream); err != nil {
					return err
				}
				if test.first != nil {
					if err := stream.Send(test.first); err != nil {
						return err
					}
				} else {
					if err := sendReady(stream, 7, 4, 1024); err != nil {
						return err
					}
					if err := stream.Send(test.later); err != nil {
						return err
					}
				}
				<-stream.Context().Done()
				return nil
			})
			defer cleanup()
			grant, advertisement := newSessionInputs(t, "slot-a")
			err := RunSession(context.Background(), rpc, testRegistration, grant, advertisement, blockingAcceptors("slot-a"))
			if !errors.Is(err, ErrSessionProtocol) {
				t.Fatalf("RunSession() error = %v, want ErrSessionProtocol", err)
			}
		})
	}
}

func TestRunSessionRejectsChannelIDReuse(t *testing.T) {
	rpc, _, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
		if _, err := receiveHello(stream); err != nil {
			return err
		}
		if err := sendReady(stream, 5, 1, 1024); err != nil {
			return err
		}
		if err := sendServerOpen(stream, 5, 2, externalproviderpb.ChannelKind_CHANNEL_KIND_ACTOR_INGRESS, "slot-a"); err != nil {
			return err
		}
		if _, err := stream.Recv(); err != nil {
			return err
		}
		if err := sendServerOpen(stream, 5, 2, externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC, "slot-a"); err != nil {
			return err
		}
		<-stream.Context().Done()
		return nil
	})
	defer cleanup()
	grant, advertisement := newSessionInputs(t, "slot-a")
	err := RunSession(context.Background(), rpc, testRegistration, grant, advertisement, blockingAcceptors("slot-a"))
	if !errors.Is(err, ErrSessionProtocol) {
		t.Fatalf("RunSession() error = %v, want channel-reuse protocol error", err)
	}
}

func TestRunSessionBackpressureResetToleratesCrossedServerTerminalFrames(t *testing.T) {
	verified := make(chan struct{})
	rpc, scriptResults, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
		if _, err := receiveHello(stream); err != nil {
			return err
		}
		if err := sendReady(stream, 11, 1, 8); err != nil {
			return err
		}
		if err := sendServerOpen(stream, 11, 2, externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC, "slot-a"); err != nil {
			return err
		}
		ack, err := stream.Recv()
		if err != nil || !ack.GetOpenAck().GetAccepted() {
			return fmt.Errorf("execution open was not accepted: %v", err)
		}
		for index := 0; index <= executionReceiveQueueDepth; index++ {
			if err := stream.Send(&externalproviderpb.ServerFrame{
				SessionGeneration: 11,
				Frame: &externalproviderpb.ServerFrame_Data{Data: &externalproviderpb.ChannelData{
					ChannelId: 2,
					Data:      []byte{byte(index + 1)},
				}},
			}); err != nil {
				return err
			}
		}
		reset, err := stream.Recv()
		if err != nil {
			return err
		}
		if reset.GetSessionGeneration() != 11 || reset.GetReset_().GetChannelId() != 2 || reset.GetReset_().GetGrpcCode() != uint32(codes.ResourceExhausted) {
			return fmt.Errorf("backpressure reset was invalid")
		}
		for _, frame := range []*externalproviderpb.ServerFrame{
			{
				SessionGeneration: 11,
				Frame:             &externalproviderpb.ServerFrame_HalfClose{HalfClose: &externalproviderpb.HalfCloseChannel{ChannelId: 2}},
			},
			{
				SessionGeneration: 11,
				Frame: &externalproviderpb.ServerFrame_Reset_{Reset_: &externalproviderpb.ResetChannel{
					ChannelId: 2, GrpcCode: uint32(codes.ResourceExhausted), Reason: "crossed backpressure reset",
				}},
			},
			{
				SessionGeneration: 11,
				Frame:             &externalproviderpb.ServerFrame_Heartbeat{Heartbeat: &externalproviderpb.Heartbeat{Nonce: 76}},
			},
		} {
			if err := stream.Send(frame); err != nil {
				return err
			}
		}
		heartbeat, err := stream.Recv()
		if err != nil || heartbeat.GetHeartbeat().GetNonce() != 76 || !heartbeat.GetHeartbeat().GetAcknowledgement() {
			return fmt.Errorf("session did not survive crossed backpressure terminal frames: %v", err)
		}
		close(verified)
		<-stream.Context().Done()
		return nil
	})
	defer cleanup()
	grant, advertisement := newSessionInputs(t, "slot-a")
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- RunSession(ctx, rpc, testRegistration, grant, advertisement, blockingAcceptors("slot-a"))
	}()
	waitTestResult(t, verified)
	cancel()
	if err := waitTestResult(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSession() error = %v, want context.Canceled", err)
	}
	if err := waitTestResult(t, scriptResults); err != nil {
		t.Fatalf("broker script error = %v", err)
	}
}

func TestRunSessionAcceptsCrossedServerTerminalFramesAfterLocalReset(t *testing.T) {
	verified := make(chan struct{})
	rpc, scriptResults, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
		if _, err := receiveHello(stream); err != nil {
			return err
		}
		const generation = 12
		if err := sendReady(stream, generation, 1, 1024); err != nil {
			return err
		}
		if err := sendServerOpen(stream, generation, 2, externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC, "slot-a"); err != nil {
			return err
		}
		if ack, err := stream.Recv(); err != nil || !ack.GetOpenAck().GetAccepted() {
			return fmt.Errorf("execution open was not accepted: %v", err)
		}
		reset, err := stream.Recv()
		if err != nil || reset.GetReset_().GetChannelId() != 2 || reset.GetReset_().GetGrpcCode() != uint32(codes.Canceled) {
			return fmt.Errorf("local execution reset was invalid: %v", err)
		}
		for _, frame := range []*externalproviderpb.ServerFrame{
			{
				SessionGeneration: generation,
				Frame: &externalproviderpb.ServerFrame_Data{Data: &externalproviderpb.ChannelData{
					ChannelId: 2, Data: []byte("crossed server data"),
				}},
			},
			{
				SessionGeneration: generation,
				Frame:             &externalproviderpb.ServerFrame_HalfClose{HalfClose: &externalproviderpb.HalfCloseChannel{ChannelId: 2}},
			},
			{
				SessionGeneration: generation,
				Frame: &externalproviderpb.ServerFrame_Reset_{Reset_: &externalproviderpb.ResetChannel{
					ChannelId: 2, GrpcCode: uint32(codes.Canceled), Reason: "crossed server reset",
				}},
			},
			{
				SessionGeneration: generation,
				Frame:             &externalproviderpb.ServerFrame_Heartbeat{Heartbeat: &externalproviderpb.Heartbeat{Nonce: 77}},
			},
		} {
			if err := stream.Send(frame); err != nil {
				return err
			}
		}
		heartbeat, err := stream.Recv()
		if err != nil || heartbeat.GetHeartbeat().GetNonce() != 77 || !heartbeat.GetHeartbeat().GetAcknowledgement() {
			return fmt.Errorf("session did not survive crossed terminal frames: %v", err)
		}
		close(verified)
		<-stream.Context().Done()
		return nil
	})
	defer cleanup()

	grant, advertisement := newSessionInputs(t, "slot-a")
	acceptors := map[string]ExecutionAcceptor{"slot-a": func(_ context.Context, connection net.Conn) error {
		return connection.Close()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- RunSession(ctx, rpc, testRegistration, grant, advertisement, acceptors)
	}()
	waitTestResult(t, verified)
	cancel()
	if err := waitTestResult(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSession() error = %v, want context.Canceled", err)
	}
	if err := waitTestResult(t, scriptResults); err != nil {
		t.Fatalf("broker script error = %v", err)
	}
}

func TestRunSessionAcceptsServerResetCrossingCompletedHalfCloses(t *testing.T) {
	verified := make(chan struct{})
	clientObservedHalfClose := make(chan struct{})
	rpc, scriptResults, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
		if _, err := receiveHello(stream); err != nil {
			return err
		}
		const generation = 14
		if err := sendReady(stream, generation, 1, 1024); err != nil {
			return err
		}
		if err := sendServerOpen(stream, generation, 2, externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC, "slot-a"); err != nil {
			return err
		}
		if ack, err := stream.Recv(); err != nil || !ack.GetOpenAck().GetAccepted() {
			return fmt.Errorf("execution open was not accepted: %v", err)
		}
		halfClose, err := stream.Recv()
		if err != nil || halfClose.GetHalfClose().GetChannelId() != 2 {
			return fmt.Errorf("client HalfClose was invalid: %v", err)
		}
		if err := stream.Send(&externalproviderpb.ServerFrame{
			SessionGeneration: generation,
			Frame:             &externalproviderpb.ServerFrame_HalfClose{HalfClose: &externalproviderpb.HalfCloseChannel{ChannelId: 2}},
		}); err != nil {
			return err
		}
		<-clientObservedHalfClose
		for _, frame := range []*externalproviderpb.ServerFrame{
			{
				SessionGeneration: generation,
				Frame: &externalproviderpb.ServerFrame_Reset_{Reset_: &externalproviderpb.ResetChannel{
					ChannelId: 2, GrpcCode: uint32(codes.Canceled), Reason: "crossed completed half-closes",
				}},
			},
			{
				SessionGeneration: generation,
				Frame:             &externalproviderpb.ServerFrame_Heartbeat{Heartbeat: &externalproviderpb.Heartbeat{Nonce: 78}},
			},
		} {
			if err := stream.Send(frame); err != nil {
				return err
			}
		}
		heartbeat, err := stream.Recv()
		if err != nil || heartbeat.GetHeartbeat().GetNonce() != 78 || !heartbeat.GetHeartbeat().GetAcknowledgement() {
			return fmt.Errorf("session did not survive Reset crossing completed HalfCloses: %v", err)
		}
		close(verified)
		<-stream.Context().Done()
		return nil
	})
	defer cleanup()

	grant, advertisement := newSessionInputs(t, "slot-a")
	acceptors := map[string]ExecutionAcceptor{"slot-a": func(_ context.Context, connection net.Conn) error {
		if err := connection.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
			return err
		}
		buffer := make([]byte, 1)
		if _, err := connection.Read(buffer); !errors.Is(err, io.EOF) {
			return fmt.Errorf("Read after server HalfClose = %v, want EOF", err)
		}
		close(clientObservedHalfClose)
		return nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- RunSession(ctx, rpc, testRegistration, grant, advertisement, acceptors)
	}()
	waitTestResult(t, verified)
	cancel()
	if err := waitTestResult(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSession() error = %v, want context.Canceled", err)
	}
	if err := waitTestResult(t, scriptResults); err != nil {
		t.Fatalf("broker script error = %v", err)
	}
}

func TestExecutionResetAndRPCFailuresDiscardPeerText(t *testing.T) {
	t.Run("channel reset", func(t *testing.T) {
		const peerReason = "peer-secret-reset-reason"
		acceptorError := make(chan error, 1)
		resetSent := make(chan struct{})
		rpc, scriptResults, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
			if _, err := receiveHello(stream); err != nil {
				return err
			}
			if err := sendReady(stream, 13, 1, 1024); err != nil {
				return err
			}
			if err := sendServerOpen(stream, 13, 2, externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC, "slot-a"); err != nil {
				return err
			}
			if _, err := stream.Recv(); err != nil {
				return err
			}
			if err := stream.Send(&externalproviderpb.ServerFrame{
				SessionGeneration: 13,
				Frame: &externalproviderpb.ServerFrame_Reset_{Reset_: &externalproviderpb.ResetChannel{
					ChannelId: 2,
					GrpcCode:  uint32(codes.Internal),
					Reason:    peerReason,
				}},
			}); err != nil {
				return err
			}
			close(resetSent)
			<-stream.Context().Done()
			return nil
		})
		defer cleanup()
		grant, advertisement := newSessionInputs(t, "slot-a")
		acceptors := map[string]ExecutionAcceptor{"slot-a": func(_ context.Context, connection net.Conn) error {
			buffer := make([]byte, 1)
			_, err := connection.Read(buffer)
			acceptorError <- err
			return err
		}}
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			result <- RunSession(ctx, rpc, testRegistration, grant, advertisement, acceptors)
		}()
		waitTestResult(t, resetSent)
		err := waitTestResult(t, acceptorError)
		if !errors.Is(err, ErrExecutionReset) || strings.Contains(err.Error(), peerReason) {
			t.Fatalf("execution Read error = %v, want sanitized ErrExecutionReset", err)
		}
		cancel()
		if err := waitTestResult(t, result); !errors.Is(err, context.Canceled) {
			t.Fatalf("RunSession() error = %v, want context.Canceled", err)
		}
		if err := waitTestResult(t, scriptResults); err != nil {
			t.Fatalf("broker script error = %v", err)
		}
	})

	t.Run("RPC status", func(t *testing.T) {
		const peerDetail = "peer-secret-status-detail"
		rpc, _, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
			if _, err := receiveHello(stream); err != nil {
				return err
			}
			return status.Error(codes.PermissionDenied, peerDetail)
		})
		defer cleanup()
		grant, advertisement := newSessionInputs(t, "slot-a")
		err := RunSession(context.Background(), rpc, testRegistration, grant, advertisement, blockingAcceptors("slot-a"))
		if err == nil || !strings.Contains(err.Error(), codes.PermissionDenied.String()) || strings.Contains(err.Error(), peerDetail) || strings.Contains(err.Error(), sessionTestCredential) {
			t.Fatalf("RunSession() error was not sanitized: %v", err)
		}
	})
}

func TestSanitizedConnectErrorClassifiesReconnectAndReplacementWithoutPeerDetail(t *testing.T) {
	for _, test := range []struct {
		name      string
		code      codes.Code
		transient bool
		replaced  bool
	}{
		{name: "unavailable", code: codes.Unavailable, transient: true},
		{name: "resource exhausted", code: codes.ResourceExhausted, transient: true},
		{name: "consumed session token", code: codes.Unauthenticated, transient: true},
		{name: "newer generation", code: codes.Aborted, replaced: true},
		{name: "permission denied", code: codes.PermissionDenied},
	} {
		t.Run(test.name, func(t *testing.T) {
			const peerDetail = "peer-secret-reconnect-detail"
			err := sanitizedConnectError(status.Error(test.code, peerDetail))
			if errors.Is(err, ErrSessionTransient) != test.transient || errors.Is(err, ErrSessionReplaced) != test.replaced {
				t.Fatalf("sanitizedConnectError() = %v", err)
			}
			if strings.Contains(err.Error(), peerDetail) {
				t.Fatalf("sanitizedConnectError() leaked peer detail: %v", err)
			}
		})
	}
}

func TestRunSessionCancelsAcceptorContextWhenChannelResets(t *testing.T) {
	acceptorStarted := make(chan struct{})
	acceptorCanceled := make(chan error, 1)
	verified := make(chan struct{})
	rpc, scriptResults, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
		if _, err := receiveHello(stream); err != nil {
			return err
		}
		if err := sendReady(stream, 15, 1, 1024); err != nil {
			return err
		}
		if err := sendServerOpen(stream, 15, 2, externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC, "slot-a"); err != nil {
			return err
		}
		ack, err := stream.Recv()
		if err != nil || !ack.GetOpenAck().GetAccepted() {
			return fmt.Errorf("execution channel was not accepted: %v", err)
		}
		<-acceptorStarted
		if err := stream.Send(&externalproviderpb.ServerFrame{
			SessionGeneration: 15,
			Frame: &externalproviderpb.ServerFrame_Reset_{Reset_: &externalproviderpb.ResetChannel{
				ChannelId: 2,
				GrpcCode:  uint32(codes.Canceled),
			}},
		}); err != nil {
			return err
		}
		if cause := <-acceptorCanceled; !errors.Is(cause, ErrExecutionReset) {
			return fmt.Errorf("acceptor cancellation cause = %v", cause)
		}
		if err := stream.Send(&externalproviderpb.ServerFrame{
			SessionGeneration: 15,
			Frame:             &externalproviderpb.ServerFrame_Heartbeat{Heartbeat: &externalproviderpb.Heartbeat{Nonce: 1}},
		}); err != nil {
			return err
		}
		heartbeat, err := stream.Recv()
		if err != nil || heartbeat.GetHeartbeat().GetNonce() != 1 || !heartbeat.GetHeartbeat().GetAcknowledgement() {
			return fmt.Errorf("session did not remain usable after channel reset: %v", err)
		}
		close(verified)
		<-stream.Context().Done()
		return nil
	})
	defer cleanup()

	grant, advertisement := newSessionInputs(t, "slot-a")
	acceptors := map[string]ExecutionAcceptor{"slot-a": func(ctx context.Context, _ net.Conn) error {
		close(acceptorStarted)
		<-ctx.Done()
		acceptorCanceled <- context.Cause(ctx)
		return nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- RunSession(ctx, rpc, testRegistration, grant, advertisement, acceptors)
	}()
	waitTestResult(t, verified)
	cancel()
	if err := waitTestResult(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSession() error = %v, want context.Canceled", err)
	}
	if err := waitTestResult(t, scriptResults); err != nil {
		t.Fatalf("broker script error = %v", err)
	}
}

func TestRunSessionSerializesConcurrentExecutionWritesAndHeartbeatReplies(t *testing.T) {
	const (
		generation  = 17
		payloadSize = 512
		heartbeats  = 12
	)
	verified := make(chan struct{})
	rpc, scriptResults, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
		if _, err := receiveHello(stream); err != nil {
			return err
		}
		if err := sendReady(stream, generation, 4, 8); err != nil {
			return err
		}
		for _, open := range []struct {
			channel uint64
			slot    string
		}{{2, "slot-a"}, {4, "slot-b"}} {
			if err := sendServerOpen(stream, generation, open.channel, externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC, open.slot); err != nil {
				return err
			}
			ack, err := stream.Recv()
			if err != nil || !ack.GetOpenAck().GetAccepted() || ack.GetOpenAck().GetChannelId() != open.channel {
				return fmt.Errorf("execution channel %d was not accepted: %v", open.channel, err)
			}
		}
		for _, channelID := range []uint64{2, 4} {
			if err := stream.Send(&externalproviderpb.ServerFrame{
				SessionGeneration: generation,
				Frame:             &externalproviderpb.ServerFrame_HalfClose{HalfClose: &externalproviderpb.HalfCloseChannel{ChannelId: channelID}},
			}); err != nil {
				return err
			}
		}
		for nonce := uint64(1); nonce <= heartbeats; nonce++ {
			if err := stream.Send(&externalproviderpb.ServerFrame{
				SessionGeneration: generation,
				Frame:             &externalproviderpb.ServerFrame_Heartbeat{Heartbeat: &externalproviderpb.Heartbeat{Nonce: nonce}},
			}); err != nil {
				return err
			}
		}
		bytesByChannel := map[uint64]int{2: 0, 4: 0}
		halfClosed := map[uint64]bool{2: false, 4: false}
		acknowledged := make(map[uint64]bool, heartbeats)
		for bytesByChannel[2] < payloadSize || bytesByChannel[4] < payloadSize || !halfClosed[2] || !halfClosed[4] || len(acknowledged) < heartbeats {
			frame, err := stream.Recv()
			if err != nil {
				return err
			}
			if frame.GetSessionGeneration() != generation {
				return fmt.Errorf("concurrent frame generation mismatch")
			}
			switch {
			case frame.GetData() != nil:
				data := frame.GetData()
				if _, known := bytesByChannel[data.GetChannelId()]; !known || len(data.GetData()) == 0 || len(data.GetData()) > 8 {
					return fmt.Errorf("invalid concurrent Data frame")
				}
				bytesByChannel[data.GetChannelId()] += len(data.GetData())
			case frame.GetHalfClose() != nil:
				channelID := frame.GetHalfClose().GetChannelId()
				if _, known := halfClosed[channelID]; !known || halfClosed[channelID] {
					return fmt.Errorf("invalid concurrent HalfClose frame")
				}
				halfClosed[channelID] = true
			case frame.GetHeartbeat() != nil:
				heartbeat := frame.GetHeartbeat()
				if !heartbeat.GetAcknowledgement() || heartbeat.GetNonce() == 0 || heartbeat.GetNonce() > heartbeats || acknowledged[heartbeat.GetNonce()] {
					return fmt.Errorf("invalid concurrent heartbeat reply")
				}
				acknowledged[heartbeat.GetNonce()] = true
			default:
				return fmt.Errorf("unexpected concurrent client frame")
			}
		}
		close(verified)
		<-stream.Context().Done()
		return nil
	})
	defer cleanup()

	grant, advertisement := newSessionInputs(t, "slot-a", "slot-b")
	start := make(chan struct{})
	var startOnce sync.Once
	accepted := make(chan struct{}, 2)
	acceptors := make(map[string]ExecutionAcceptor, 2)
	for _, slotID := range []string{"slot-a", "slot-b"} {
		slotID := slotID
		acceptors[slotID] = func(_ context.Context, connection net.Conn) error {
			accepted <- struct{}{}
			<-start
			payload := bytes.Repeat([]byte(slotID[len(slotID)-1:]), payloadSize)
			if _, err := connection.Write(payload); err != nil {
				return err
			}
			return connection.(interface{ CloseWrite() error }).CloseWrite()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- RunSession(ctx, rpc, testRegistration, grant, advertisement, acceptors)
	}()
	waitTestResult(t, accepted)
	waitTestResult(t, accepted)
	startOnce.Do(func() { close(start) })
	waitTestResult(t, verified)
	cancel()
	if err := waitTestResult(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSession() error = %v, want context.Canceled", err)
	}
	if err := waitTestResult(t, scriptResults); err != nil {
		t.Fatalf("broker script error = %v", err)
	}
}

func TestRunSessionContextCancellationInterruptsWaitingReady(t *testing.T) {
	helloSeen := make(chan struct{})
	rpc, scriptResults, cleanup := startScriptedBroker(t, func(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) error {
		if _, err := receiveHello(stream); err != nil {
			return err
		}
		close(helloSeen)
		<-stream.Context().Done()
		return nil
	})
	defer cleanup()
	grant, advertisement := newSessionInputs(t, "slot-a")
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- RunSession(ctx, rpc, testRegistration, grant, advertisement, blockingAcceptors("slot-a"))
	}()
	waitTestResult(t, helloSeen)
	cancel()
	if err := waitTestResult(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSession() error = %v, want context.Canceled", err)
	}
	if err := waitTestResult(t, scriptResults); err != nil {
		t.Fatalf("broker script error = %v", err)
	}
}

func TestPrepareSessionRejectsUnboundOrAmbiguousCapacity(t *testing.T) {
	grant, advertisement := newSessionInputs(t, "slot-a")
	t.Cleanup(grant.Destroy)
	tests := []struct {
		name      string
		advertise managed.ConnectAdvertisement
		acceptors map[string]ExecutionAcceptor
	}{
		{name: "missing acceptor", advertise: advertisement, acceptors: nil},
		{name: "extra acceptor", advertise: advertisement, acceptors: blockingAcceptors("slot-a", "slot-b")},
		{name: "policy mismatch", advertise: managed.ConnectAdvertisement{PolicyDigest: strings.Repeat("b", 64), Slots: advertisement.Slots}, acceptors: blockingAcceptors("slot-a")},
		{name: "duplicate slot", advertise: managed.ConnectAdvertisement{PolicyDigest: testPolicyDigest, Slots: []managed.AdvertisedSlot{
			{SlotID: "slot-a", SlotProfileID: "default"},
			{SlotID: "slot-a", SlotProfileID: "default"},
		}}, acceptors: blockingAcceptors("slot-a")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := prepareSession(testRegistration, grant, test.advertise, test.acceptors); err == nil {
				t.Fatal("prepareSession() accepted invalid capacity binding")
			}
		})
	}
}
