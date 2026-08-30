package substrateclient

import (
	"fmt"

	"github.com/agent-substrate/substrate/pkg/proto/externalproviderpb"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// Client owns one TLS-authenticated connection to the dedicated Substrate
// external-provider Broker listener.
type Client struct {
	connection *grpc.ClientConn
	rpc        externalproviderpb.ExternalProviderBrokerClient
}

// NewClient creates a lazy gRPC client from one validated owner-trusted
// cluster profile. No Cloudflare-specific transport or insecure fallback is
// installed.
func NewClient(profile managed.ClusterProfile) (*Client, error) {
	transport, err := managed.NewBrokerTransportConfig(profile)
	if err != nil {
		return nil, err
	}
	tlsConfig, err := transport.TLSConfig()
	if err != nil {
		return nil, err
	}
	connection, err := grpc.NewClient(
		transport.Target(),
		grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)),
		grpc.WithAuthority(transport.Authority()),
		grpc.WithDisableRetry(),
	)
	if err != nil {
		return nil, fmt.Errorf("create managed Substrate Broker client: %w", err)
	}
	return &Client{connection: connection, rpc: externalproviderpb.NewExternalProviderBrokerClient(connection)}, nil
}

// RPC returns the generated protocol client without exposing the underlying
// connection or TLS configuration.
func (client *Client) RPC() externalproviderpb.ExternalProviderBrokerClient {
	if client == nil {
		return nil
	}
	return client.rpc
}

// Close releases the gRPC client transport.
func (client *Client) Close() error {
	if client == nil || client.connection == nil {
		return nil
	}
	return client.connection.Close()
}
