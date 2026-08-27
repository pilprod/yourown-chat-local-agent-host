package managedruntime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLoopbackHTTPProbeRequiresReadyWithoutFollowingRedirects(t *testing.T) {
	expectation := ReadinessExpectation{Token: strings.Repeat("a", 64)}
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case readinessPath:
			response.Header().Set(readinessTokenHeader, expectation.Token)
			response.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(response, request)
		}
	}))
	defer server.Close()
	if !strings.HasPrefix(server.URL, "http://127.0.0.1:") {
		t.Skip("httptest server did not bind IPv4 loopback")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	expectation.Endpoint = server.URL + readinessPath
	if err := NewLoopbackHTTPProbe().Wait(ctx, expectation); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}

	redirect := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == readinessPath {
			http.Redirect(response, request, "/healthy", http.StatusTemporaryRedirect)
			return
		}
		response.WriteHeader(http.StatusNoContent)
	}))
	defer redirect.Close()
	if !strings.HasPrefix(redirect.URL, "http://127.0.0.1:") {
		t.Skip("httptest redirect server did not bind IPv4 loopback")
	}
	redirectCtx, redirectCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer redirectCancel()
	if err := NewLoopbackHTTPProbe().Wait(redirectCtx, ReadinessExpectation{Endpoint: redirect.URL + readinessPath, Token: expectation.Token}); err == nil {
		t.Fatal("Wait() followed a readiness redirect")
	}
}

func TestLoopbackHTTPProbeRejectsAStaleSuccessfulEndpointWithoutNonce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set(readinessTokenHeader, strings.Repeat("b", 64))
		response.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	if !strings.HasPrefix(server.URL, "http://127.0.0.1:") {
		t.Skip("httptest server did not bind IPv4 loopback")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	err := NewLoopbackHTTPProbe().Wait(ctx, ReadinessExpectation{
		Endpoint: server.URL + readinessPath,
		Token:    strings.Repeat("a", 64),
	})
	if err == nil {
		t.Fatal("Wait() accepted a stale service that did not know the launch nonce")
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
