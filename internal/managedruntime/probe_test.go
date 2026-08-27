package managedruntime

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedtransport"
)

func TestLoopbackHTTPProbeAuthenticatesBeforeHTTPAndRequiresExactHeader(t *testing.T) {
	expectation := ReadinessExpectation{Token: strings.Repeat("a", 64)}
	var handled atomic.Int32
	serverURL := startAuthenticatedHTTPServer(t, expectation.Token, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		handled.Add(1)
		if request.URL.Path != readinessPath {
			http.NotFound(response, request)
			return
		}
		response.Header().Set(readinessTokenHeader, expectation.Token)
		response.WriteHeader(http.StatusNoContent)
	}))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	expectation.Endpoint = serverURL + readinessPath
	if err := NewLoopbackHTTPProbe().Wait(ctx, expectation); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	if handled.Load() != 1 {
		t.Fatalf("authenticated readiness handler calls = %d, want 1", handled.Load())
	}

	unauthenticated := &http.Client{Timeout: time.Second}
	if response, err := unauthenticated.Get(expectation.Endpoint); err == nil {
		_ = response.Body.Close()
		t.Fatalf("unauthenticated readiness returned status %d", response.StatusCode)
	}
	if handled.Load() != 1 {
		t.Fatalf("unauthenticated HTTP reached readiness handler; calls = %d", handled.Load())
	}
}

func TestLoopbackHTTPProbeDoesNotFollowRedirects(t *testing.T) {
	token := strings.Repeat("a", 64)
	serverURL := startAuthenticatedHTTPServer(t, token, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == readinessPath {
			http.Redirect(response, request, "/healthy", http.StatusTemporaryRedirect)
			return
		}
		response.Header().Set(readinessTokenHeader, token)
		response.WriteHeader(http.StatusNoContent)
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := NewLoopbackHTTPProbe().Wait(ctx, ReadinessExpectation{Endpoint: serverURL + readinessPath, Token: token}); err == nil {
		t.Fatal("Wait() followed a readiness redirect")
	}
}

func TestLoopbackHTTPProbeRejectsAStaleSuccessfulEndpointWithoutNonce(t *testing.T) {
	token := strings.Repeat("a", 64)
	serverURL := startAuthenticatedHTTPServer(t, token, http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set(readinessTokenHeader, strings.Repeat("b", 64))
		response.WriteHeader(http.StatusNoContent)
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	err := NewLoopbackHTTPProbe().Wait(ctx, ReadinessExpectation{Endpoint: serverURL + readinessPath, Token: token})
	if err == nil {
		t.Fatal("Wait() accepted a stale service that did not know the launch nonce")
	}
}

func TestLoopbackHTTPProbeRejectsNilDialResultWithoutPanicking(t *testing.T) {
	probe := &LoopbackHTTPProbe{dialContext: func(context.Context, string, string) (net.Conn, error) { return nil, nil }}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := probe.Wait(ctx, ReadinessExpectation{
		Endpoint: "http://127.0.0.1:8081" + readinessPath,
		Token:    strings.Repeat("a", 64),
	}); err == nil {
		t.Fatal("Wait() accepted a nil dial result")
	}
}

func TestReadinessURLRejectsNonLoopbackAndAmbiguousURLs(t *testing.T) {
	for _, endpoint := range []string{
		"https://127.0.0.1:8081/readyz",
		"http://example.com:8081/readyz",
		"http://127.0.0.1:8081/readyz?ok=true",
		"http://127.0.0.1:8081/other",
		"http://127.0.0.1:not-a-port/readyz",
	} {
		if err := validateReadinessURL(endpoint); err == nil {
			t.Fatalf("validateReadinessURL(%q) unexpectedly succeeded", endpoint)
		}
	}
}

func startAuthenticatedHTTPServer(t *testing.T, token string, handler http.Handler) string {
	t.Helper()
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := managedtransport.WrapListener(raw, token)
	if err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return "http://" + raw.Addr().String()
}
