package managedruntime

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/substrateclient"
)

type actorEgressDialCall struct {
	slotID      string
	identity    substrateclient.ActorEgressIdentity
	destination string
}

type fakeActorEgressDialer struct {
	calls      chan actorEgressDialCall
	connection net.Conn
}

func (dialer *fakeActorEgressDialer) DialActorEgress(
	_ context.Context,
	slotID string,
	identity substrateclient.ActorEgressIdentity,
	destination string,
) (net.Conn, error) {
	dialer.calls <- actorEgressDialCall{slotID: slotID, identity: identity, destination: destination}
	if dialer.connection == nil {
		return nil, ErrActorRuntimeUnavailable
	}
	return dialer.connection, nil
}

func TestCanonicalNativeEgressDestinationPreservesClusterDNS(t *testing.T) {
	for input, want := range map[string]string{
		"Service.Namespace.SVC:0443": "service.namespace.svc:443",
		"10.0.0.4:8443":              "10.0.0.4:8443",
		"[2001:db8::1]:443":          "[2001:db8::1]:443",
	} {
		got, err := canonicalNativeEgressDestination(input)
		if err != nil || got != want {
			t.Errorf("canonicalNativeEgressDestination(%q) = (%q, %v), want %q", input, got, err, want)
		}
	}
	for _, invalid := range []string{"service.namespace.svc", "bad_name:443", "service.namespace.svc:0", " service.namespace.svc:443"} {
		if got, err := canonicalNativeEgressDestination(invalid); err == nil {
			t.Errorf("canonicalNativeEgressDestination(%q) = %q, want rejection", invalid, got)
		}
	}
}

func TestNativeActorEgressDialContextSurvivesCallerCancellation(t *testing.T) {
	type contextKey string
	const key contextKey = "request-value"
	requestContext, cancelRequest := context.WithCancel(context.WithValue(context.Background(), key, "preserved"))
	dialContext, cancelDial := nativeActorEgressDialContext(requestContext)
	defer cancelDial()

	cancelRequest()
	if err := requestContext.Err(); err == nil {
		t.Fatal("request context was not canceled")
	}
	if err := dialContext.Err(); err != nil {
		t.Fatalf("Actor egress dial context inherited caller cancellation: %v", err)
	}
	if got := dialContext.Value(key); got != "preserved" {
		t.Fatalf("Actor egress dial context value = %v, want preserved", got)
	}
	if deadline, ok := dialContext.Deadline(); !ok || time.Until(deadline) <= 0 || time.Until(deadline) > nativeEgressDialTimeout {
		t.Fatalf("Actor egress dial context deadline = (%v, %v), want bounded future deadline", deadline, ok)
	}
}

func TestNativeActorEgressProxyAuthenticatesAndTunnelsClusterDNS(t *testing.T) {
	upstream, peer := net.Pipe()
	defer peer.Close()
	dialer := &fakeActorEgressDialer{calls: make(chan actorEgressDialCall, 1), connection: upstream}
	identity := substrateclient.ActorEgressIdentity{
		Atespace: "tenant-a",
		Name:     "actor-a",
		UID:      "00000000-0000-4000-8000-000000000021",
	}
	proxy, err := startNativeActorEgressProxy(context.Background(), "codex-0000", identity, dialer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = proxy.Close(ctx)
	})
	parsed, err := url.Parse(proxy.URL())
	if err != nil {
		t.Fatal(err)
	}
	password, ok := parsed.User.Password()
	if !ok || password == "" {
		t.Fatal("proxy URL did not contain an activation-scoped credential")
	}
	connection, err := net.Dial("tcp", parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	authorization := base64.StdEncoding.EncodeToString([]byte(parsed.User.Username() + ":" + password))
	if _, err := fmt.Fprintf(connection,
		"CONNECT Service.Namespace.SVC:0443 HTTP/1.1\r\nHost: Service.Namespace.SVC:0443\r\nProxy-Authorization: Basic %s\r\n\r\n",
		authorization,
	); err != nil {
		t.Fatal(err)
	}
	request := &http.Request{Method: http.MethodConnect}
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, request)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("proxy response = (%v, %v)", response, err)
	}
	call := <-dialer.calls
	if call.slotID != "codex-0000" || call.identity != identity || call.destination != "service.namespace.svc:443" {
		t.Fatalf("Actor egress dial call = %+v", call)
	}
	peerResult := make(chan error, 1)
	go func() {
		buffer := make([]byte, 4)
		if _, err := io.ReadFull(peer, buffer); err != nil {
			peerResult <- err
			return
		}
		if string(buffer) != "ping" {
			peerResult <- fmt.Errorf("peer payload = %q", buffer)
			return
		}
		_, err := peer.Write([]byte("pong"))
		peerResult <- err
	}()
	if _, err := connection.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	responseBytes := make([]byte, 4)
	if _, err := io.ReadFull(reader, responseBytes); err != nil || string(responseBytes) != "pong" {
		t.Fatalf("proxy tunnel response = (%q, %v)", responseBytes, err)
	}
	if err := <-peerResult; err != nil {
		t.Fatal(err)
	}
}

func TestNativeActorEgressProxyRejectsMissingCredential(t *testing.T) {
	dialer := &fakeActorEgressDialer{calls: make(chan actorEgressDialCall, 1)}
	proxy, err := startNativeActorEgressProxy(context.Background(), "codex-0000", substrateclient.ActorEgressIdentity{
		Atespace: "tenant-a", Name: "actor-a", UID: "00000000-0000-4000-8000-000000000021",
	}, dialer)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = proxy.Close(ctx)
	}()
	parsed, _ := url.Parse(proxy.URL())
	response, err := http.DefaultClient.Do(&http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Scheme: "http", Host: parsed.Host},
		Host:   "service.namespace.svc:443",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("unauthenticated proxy status = %d", response.StatusCode)
	}
	select {
	case call := <-dialer.calls:
		t.Fatalf("unauthenticated proxy reached Actor egress dialer: %+v", call)
	default:
	}
}

var _ substrateclient.ActorEgressDialer = (*fakeActorEgressDialer)(nil)
