package substrateclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

type actorRuntimeTestDialer struct {
	connection net.Conn
	err        error

	mu    sync.Mutex
	slots []string
}

func (dialer *actorRuntimeTestDialer) DialActorRuntime(_ context.Context, slotID string) (net.Conn, error) {
	dialer.mu.Lock()
	dialer.slots = append(dialer.slots, slotID)
	dialer.mu.Unlock()
	return dialer.connection, dialer.err
}

func TestActorIngressAcceptorProxiesOneExactRuntime(t *testing.T) {
	cluster, ingress := actorIngressTCPPair(t)
	runtime, localRuntime := actorIngressTCPPair(t)
	for _, connection := range []net.Conn{cluster, ingress, runtime, localRuntime} {
		t.Cleanup(func() { _ = connection.Close() })
		if err := connection.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	dialer := &actorRuntimeTestDialer{connection: runtime}
	acceptor, err := NewActorIngressAcceptor("slot-a", dialer)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- acceptor(t.Context(), ingress) }()

	if _, err := cluster.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	if err := cluster.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	request, err := io.ReadAll(localRuntime)
	if err != nil || string(request) != "request" {
		t.Fatalf("runtime request = %q, %v", request, err)
	}
	if _, err := localRuntime.Write([]byte("response")); err != nil {
		t.Fatal(err)
	}
	if err := localRuntime.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	response, err := io.ReadAll(cluster)
	if err != nil || string(response) != "response" {
		t.Fatalf("cluster response = %q, %v", response, err)
	}
	if err := <-result; err != nil {
		t.Fatalf("Actor ingress acceptor error = %v", err)
	}
	dialer.mu.Lock()
	defer dialer.mu.Unlock()
	if len(dialer.slots) != 1 || dialer.slots[0] != "slot-a" {
		t.Fatalf("runtime dial slots = %v", dialer.slots)
	}
}

func TestActorIngressAcceptorCancelsBothDirections(t *testing.T) {
	cluster, ingress := actorIngressTCPPair(t)
	runtime, localRuntime := actorIngressTCPPair(t)
	for _, connection := range []net.Conn{cluster, ingress, runtime, localRuntime} {
		t.Cleanup(func() { _ = connection.Close() })
	}
	acceptor, err := NewActorIngressAcceptor("slot-a", &actorRuntimeTestDialer{connection: runtime})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- acceptor(ctx, ingress) }()
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Actor ingress cancellation error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Actor ingress acceptor did not stop after cancellation")
	}
}

func TestActorIngressAcceptorDoesNotExposeDialFailure(t *testing.T) {
	acceptor, err := NewActorIngressAcceptor("slot-a", &actorRuntimeTestDialer{err: fmt.Errorf("secret local endpoint")})
	if err != nil {
		t.Fatal(err)
	}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	err = acceptor(t.Context(), left)
	if !errors.Is(err, ErrActorIngressProxy) || err.Error() != ErrActorIngressProxy.Error() {
		t.Fatalf("Actor ingress dial error = %v, want sanitized sentinel", err)
	}
}

func TestActorIngressAcceptorRejectsInvalidConfiguration(t *testing.T) {
	if _, err := NewActorIngressAcceptor("invalid slot", &actorRuntimeTestDialer{}); err == nil {
		t.Fatal("NewActorIngressAcceptor() accepted an invalid slot ID")
	}
	if _, err := NewActorIngressAcceptor("slot-a", nil); err == nil {
		t.Fatal("NewActorIngressAcceptor() accepted a nil dialer")
	}
}

func actorIngressTCPPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan net.Conn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- connection
	}()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		_ = listener.Close()
		t.Fatal(err)
	}
	defer listener.Close()
	select {
	case server := <-accepted:
		return client, server
	case err := <-acceptErr:
		_ = client.Close()
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		_ = client.Close()
		t.Fatal("accept local test connection timed out")
	}
	return nil, nil
}
