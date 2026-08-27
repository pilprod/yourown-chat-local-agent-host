package managedruntime

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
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
	client *http.Client
}

// NewLoopbackHTTPProbe returns the production readiness probe.
func NewLoopbackHTTPProbe() *LoopbackHTTPProbe {
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: probeRequestTimeout}).DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          2,
		MaxIdleConnsPerHost:   1,
		IdleConnTimeout:       5 * time.Second,
		ResponseHeaderTimeout: probeRequestTimeout,
	}
	return &LoopbackHTTPProbe{client: &http.Client{
		Transport: transport,
		Timeout:   probeRequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// Wait polls until /readyz returns a 2xx response carrying the exact per-launch
// readiness nonce or the caller's bounded context expires. Response bodies are
// discarded through a small cap.
func (probe *LoopbackHTTPProbe) Wait(ctx context.Context, expectation ReadinessExpectation) error {
	if probe == nil || probe.client == nil {
		return fmt.Errorf("managed runtime readiness probe is unavailable")
	}
	if err := validateReadinessURL(expectation.Endpoint); err != nil {
		return err
	}
	if !readinessTokenPattern.MatchString(expectation.Token) {
		return fmt.Errorf("managed runtime readiness token is invalid")
	}
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, expectation.Endpoint, nil)
		if err != nil {
			return fmt.Errorf("construct managed runtime readiness request: %w", err)
		}
		response, requestErr := probe.client.Do(request)
		if requestErr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maximumProbeBody))
			_ = response.Body.Close()
			if response.StatusCode >= 200 && response.StatusCode < 300 && response.Header.Get(readinessTokenHeader) == expectation.Token {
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
