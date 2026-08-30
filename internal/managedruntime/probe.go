package managedruntime

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedtransport"
)

const (
	probeInterval        = 100 * time.Millisecond
	probeRequestTimeout  = 2 * time.Second
	maximumProbeBody     = 4 << 10
	readinessTokenHeader = "X-YourOwn-Chat-Readiness-Token"
)

// LoopbackHTTPProbe probes only controller-validated loopback URLs. It does
// not use environment proxies or follow redirects.
type LoopbackHTTPProbe struct {
	dialContext func(context.Context, string, string) (net.Conn, error)
}

// NewLoopbackHTTPProbe returns the production readiness probe.
func NewLoopbackHTTPProbe() *LoopbackHTTPProbe {
	return &LoopbackHTTPProbe{dialContext: (&net.Dialer{Timeout: probeRequestTimeout}).DialContext}
}

// Wait polls until /readyz returns a 2xx response carrying the exact per-launch
// readiness nonce or the caller's bounded context expires. The independent
// transport nonce authenticates each connection before HTTP bytes. Response
// bodies are discarded through a small cap.
func (probe *LoopbackHTTPProbe) Wait(ctx context.Context, expectation ReadinessExpectation) error {
	if probe == nil || probe.dialContext == nil {
		return fmt.Errorf("managed runtime readiness probe is unavailable")
	}
	if err := validateReadinessURL(expectation.Endpoint); err != nil {
		return err
	}
	if !readinessTokenPattern.MatchString(expectation.ReadinessToken) {
		return fmt.Errorf("managed runtime readiness token is invalid")
	}
	if !readinessTokenPattern.MatchString(expectation.TransportToken) {
		return fmt.Errorf("managed runtime transport token is invalid")
	}
	// A Transport is scoped to one activation token. It must never reuse an
	// authenticated idle connection for a later activation.
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(dialCtx context.Context, network, address string) (net.Conn, error) {
			connection, err := probe.dialContext(dialCtx, network, address)
			if err != nil {
				return nil, err
			}
			if connection == nil {
				return nil, managedtransport.ErrPreambleWrite
			}
			if err := managedtransport.AuthenticateClient(dialCtx, connection, expectation.TransportToken, expectation.TransportProtocol); err != nil {
				_ = connection.Close()
				return nil, err
			}
			return connection, nil
		},
		ForceAttemptHTTP2:     false,
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: probeRequestTimeout,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   probeRequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, expectation.Endpoint, nil)
		if err != nil {
			return fmt.Errorf("construct managed runtime readiness request: %w", err)
		}
		response, requestErr := client.Do(request)
		if requestErr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maximumProbeBody))
			_ = response.Body.Close()
			if response.StatusCode >= 200 && response.StatusCode < 300 && response.Header.Get(readinessTokenHeader) == expectation.ReadinessToken {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

var _ ReadinessProbe = (*LoopbackHTTPProbe)(nil)
