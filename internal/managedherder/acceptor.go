package managedherder

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/agent-substrate/substrate/pkg/proto/ateletpb"
	"google.golang.org/grpc"
)

const maximumHerderMessageBytes = 1 << 20

var ErrExecutionServe = errors.New("managed ExternalSlot execution service failed")

// NewExecutionAcceptor serves one slot-local AteomHerder over exactly one
// Broker-opened logical byte stream. No reflection, health, or unrelated gRPC
// service is registered on this control-plane connection.
func NewExecutionAcceptor(service *Service) (func(context.Context, net.Conn) error, error) {
	if service == nil || service.controller == nil {
		return nil, fmt.Errorf("managed ExternalSlot service is required")
	}
	return func(ctx context.Context, connection net.Conn) error {
		if ctx == nil || connection == nil {
			return ErrExecutionServe
		}
		listener := newSingleConnectionListener(connection)
		server := grpc.NewServer(
			grpc.MaxRecvMsgSize(maximumHerderMessageBytes),
			grpc.MaxSendMsgSize(maximumHerderMessageBytes),
			grpc.MaxConcurrentStreams(8),
			grpc.WaitForHandlers(true),
		)
		ateletpb.RegisterAteomHerderServer(server, service)
		serveDone := make(chan error, 1)
		go func() { serveDone <- server.Serve(listener) }()
		select {
		case err := <-serveDone:
			_ = listener.Close()
			if err == nil || errors.Is(err, grpc.ErrServerStopped) {
				return nil
			}
			return ErrExecutionServe
		case <-ctx.Done():
			server.Stop()
			_ = listener.Close()
			<-serveDone
			return ctx.Err()
		}
	}, nil
}

type singleConnectionListener struct {
	connection net.Conn
	closed     chan struct{}

	mu       sync.Mutex
	accepted bool
	close    sync.Once
}

func newSingleConnectionListener(connection net.Conn) *singleConnectionListener {
	return &singleConnectionListener{connection: connection, closed: make(chan struct{})}
}

func (listener *singleConnectionListener) Accept() (net.Conn, error) {
	listener.mu.Lock()
	if !listener.accepted {
		listener.accepted = true
		connection := listener.connection
		listener.mu.Unlock()
		return connection, nil
	}
	listener.mu.Unlock()
	<-listener.closed
	return nil, net.ErrClosed
}

func (listener *singleConnectionListener) Close() error {
	listener.close.Do(func() { close(listener.closed) })
	return nil
}

func (listener *singleConnectionListener) Addr() net.Addr {
	return listener.connection.LocalAddr()
}

var _ net.Listener = (*singleConnectionListener)(nil)
