package reversehttps

import (
	"bytes"
	"math"
	"net/http"
	"testing"

	basetransport "github.com/pilprod/yourown-chat-local-agent-host/internal/transport"
)

func TestBoundedResponseWriterRejectsOversizedBodyAndUnsafeHeaders(t *testing.T) {
	writer := newBoundedResponseWriter()
	written, err := writer.Write(bytes.Repeat([]byte{'x'}, maxPayloadBytes+1))
	if err == nil || written != maxPayloadBytes {
		t.Fatalf("Write() = (%d, %v), want bounded error", written, err)
	}
	if _, _, _, err := writer.result(); err == nil {
		t.Fatal("result() accepted an oversized response")
	}

	writer = newBoundedResponseWriter()
	writer.Header().Set("Authorization", "Bearer local-secret")
	writer.WriteHeader(http.StatusOK)
	if _, _, _, err := writer.result(); err == nil {
		t.Fatal("result() accepted an authorization response header")
	}

	writer = newBoundedResponseWriter()
	writer.Header().Set("X-Unapproved", "value")
	writer.WriteHeader(http.StatusOK)
	if _, _, _, err := writer.result(); err == nil {
		t.Fatal("result() accepted a non-allowlisted response header")
	}
}

func TestTransportRequiresHTTPSAndFixedRuntime(t *testing.T) {
	if _, err := NewTransport(Config{Runtime: "other", MaxConcurrency: 1, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), TokenSource: staticTokenSource()}); err == nil {
		t.Fatal("NewTransport() accepted an unsupported runtime")
	}

	factory, err := NewTransport(Config{Runtime: RuntimeCodex, MaxConcurrency: 1, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), TokenSource: staticTokenSource()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = factory.NewConnector(basetransport.ConnectorConfig{
		Cluster: basetransport.ClusterProfile{
			ID:           "cluster-1",
			ControlPlane: "https://control.example.test",
			Connector:    basetransport.ConnectorProfile{Transport: basetransport.TransportReverseHTTPS, Endpoint: "http://gateway.example.test"},
		},
		Identity: basetransport.SlotIdentity{Device: basetransport.DeviceIdentity{ID: "device-1"}, ID: "slot-1"},
	})
	if err == nil {
		t.Fatal("NewConnector() accepted a non-TLS endpoint")
	}
	if _, err := NewTransport(Config{Runtime: RuntimeCodex, MaxConcurrency: maxConnectorConcurrency + 1, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), TokenSource: staticTokenSource()}); err == nil {
		t.Fatal("NewTransport() accepted concurrency above the broker limit")
	}
}

func TestConnectResponseRejectsOverflowingPollTimeout(t *testing.T) {
	response := connectResponse{SessionID: "session-1", Generation: 1, PollTimeoutMS: math.MaxInt64}
	if err := response.validate(0); err == nil {
		t.Fatal("connect response accepted an overflowing poll timeout")
	}
}
