package reversehttps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	basetransport "github.com/pilprod/yourown-chat-local-agent-host/internal/transport"
)

const testToken = "0123456789abcdef0123456789abcdef"

type httpClientFunc func(*http.Request) (*http.Response, error)

func (function httpClientFunc) Do(request *http.Request) (*http.Response, error) {
	return function(request)
}

func TestConnectorRegistersOneRuntimeAndBecomesReady(t *testing.T) {
	connectRequestSeen := make(chan connectRequest, 1)
	client := httpClientFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Scheme != "https" || request.URL.Host != "gateway.example.test" {
			t.Fatalf("request target = %s", request.URL.Redacted())
		}
		if request.Header.Get("Authorization") != "Bearer "+testToken {
			t.Fatal("request is missing connector authentication")
		}
		switch request.URL.Path {
		case "/agent-gateway/v1/connect":
			var payload connectRequest
			decodeRequestJSON(t, request, &payload)
			connectRequestSeen <- payload
			return jsonHTTPResponse(http.StatusOK, connectResponse{SessionID: "session-1", Generation: 1, PollTimeoutMS: 1000}), nil
		case "/agent-gateway/v1/poll":
			<-request.Context().Done()
			return nil, request.Context().Err()
		default:
			t.Fatalf("unexpected path %q", request.URL.Path)
			return nil, nil
		}
	})
	connector := newTestConnector(t, RuntimeCodex, 3, client, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("handler must not run without a request frame")
	}), staticTokenSource())

	startConnector(t, connector)
	if got := connector.Status().State; got != basetransport.StateReady {
		t.Fatalf("Status().State = %q, want ready", got)
	}
	payload := <-connectRequestSeen
	if payload.ProtocolVersion != protocolVersion || payload.DeviceID != "device-1" || payload.SlotID != "slot-1" || payload.Runtime != RuntimeCodex || payload.MaxConcurrency != 3 {
		t.Fatalf("unexpected connect payload: %#v", payload)
	}
	wantPaths := []string{"/codex/v1/invoke", "/codex/v1/.well-known/agent-card.json"}
	if strings.Join(payload.AllowedPaths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("allowed paths = %#v, want %#v", payload.AllowedPaths, wantPaths)
	}
	stopConnector(t, connector)
	if got := connector.Status().State; got != basetransport.StateStopped {
		t.Fatalf("Status().State = %q, want stopped", got)
	}
}

func TestConnectorForwardsExactLocalResponse(t *testing.T) {
	completion := make(chan completeRequest, 1)
	var polls atomic.Int32
	client := httpClientFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/agent-gateway/v1/connect":
			return jsonHTTPResponse(http.StatusOK, connectResponse{SessionID: "session-1", Generation: 1, PollTimeoutMS: 1000}), nil
		case "/agent-gateway/v1/poll":
			if polls.Add(1) == 1 {
				return jsonHTTPResponse(http.StatusOK, requestFrame("request-1", "payload")), nil
			}
			<-request.Context().Done()
			return nil, request.Context().Err()
		case "/agent-gateway/v1/complete":
			var payload completeRequest
			decodeRequestJSON(t, request, &payload)
			completion <- payload
			return emptyHTTPResponse(http.StatusNoContent), nil
		default:
			t.Fatalf("unexpected path %q", request.URL.Path)
			return nil, nil
		}
	})
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		contents, err := io.ReadAll(request.Body)
		if err != nil {
			t.Error(err)
		}
		if string(contents) != "payload" || request.URL.Path != "/codex/v1/invoke" {
			t.Errorf("unexpected local request path/body")
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("ETag", `"result-1"`)
		writer.WriteHeader(http.StatusCreated)
		_, _ = writer.Write([]byte("exact response"))
	})
	connector := newTestConnector(t, RuntimeCodex, 1, client, handler, staticTokenSource())
	startConnector(t, connector)

	select {
	case got := <-completion:
		if got.SessionID != "session-1" || got.Generation != 1 || got.RequestID != "request-1" || got.StatusCode != http.StatusCreated {
			t.Fatalf("unexpected completion envelope: %#v", got)
		}
		if string(got.Body) != "exact response" || got.Headers.Get("Content-Type") != "application/json" || got.Headers.Get("ETag") != `"result-1"` {
			t.Fatalf("completion did not preserve local response: %#v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for completion")
	}
	stopConnector(t, connector)
}

func TestCancelFrameCancelsHandlerAndSuppressesCompletion(t *testing.T) {
	handlerStarted := make(chan struct{})
	handlerCancelled := make(chan struct{})
	completion := make(chan struct{}, 1)
	var polls atomic.Int32
	client := httpClientFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/agent-gateway/v1/connect":
			return jsonHTTPResponse(http.StatusOK, connectResponse{SessionID: "session-1", Generation: 1, PollTimeoutMS: 1000}), nil
		case "/agent-gateway/v1/poll":
			switch polls.Add(1) {
			case 1:
				return jsonHTTPResponse(http.StatusOK, requestFrame("request-1", "wait")), nil
			case 2:
				return jsonHTTPResponse(http.StatusOK, pollFrame{Type: "cancel", RequestID: "request-1"}), nil
			default:
				<-request.Context().Done()
				return nil, request.Context().Err()
			}
		case "/agent-gateway/v1/complete":
			completion <- struct{}{}
			return emptyHTTPResponse(http.StatusNoContent), nil
		default:
			t.Fatalf("unexpected path %q", request.URL.Path)
			return nil, nil
		}
	})
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		close(handlerStarted)
		<-request.Context().Done()
		close(handlerCancelled)
		writer.WriteHeader(http.StatusRequestTimeout)
	})
	connector := newTestConnector(t, RuntimeCodex, 1, client, handler, staticTokenSource())
	startConnector(t, connector)

	waitChannel(t, handlerStarted, "handler start")
	waitChannel(t, handlerCancelled, "handler cancellation")
	select {
	case <-completion:
		t.Fatal("cancelled request produced a completion")
	case <-time.After(100 * time.Millisecond):
	}
	stopConnector(t, connector)
}

func TestMaxConcurrencyIsAHardDispatchBound(t *testing.T) {
	releaseFirst := make(chan struct{})
	completions := make(chan completeRequest, 2)
	var polls atomic.Int32
	var invocations atomic.Int32
	client := httpClientFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/agent-gateway/v1/connect":
			return jsonHTTPResponse(http.StatusOK, connectResponse{SessionID: "session-1", Generation: 1, PollTimeoutMS: 1000}), nil
		case "/agent-gateway/v1/poll":
			switch polls.Add(1) {
			case 1:
				return jsonHTTPResponse(http.StatusOK, requestFrame("request-1", "first")), nil
			case 2:
				return jsonHTTPResponse(http.StatusOK, requestFrame("request-2", "second")), nil
			default:
				<-request.Context().Done()
				return nil, request.Context().Err()
			}
		case "/agent-gateway/v1/complete":
			var payload completeRequest
			decodeRequestJSON(t, request, &payload)
			completions <- payload
			return emptyHTTPResponse(http.StatusNoContent), nil
		default:
			t.Fatalf("unexpected path %q", request.URL.Path)
			return nil, nil
		}
	})
	handler := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		invocations.Add(1)
		<-releaseFirst
		writer.WriteHeader(http.StatusOK)
	})
	connector := newTestConnector(t, RuntimeCodex, 1, client, handler, staticTokenSource())
	startConnector(t, connector)

	var overloaded completeRequest
	select {
	case overloaded = <-completions:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for capacity rejection")
	}
	if overloaded.RequestID != "request-2" || overloaded.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("capacity completion = %#v", overloaded)
	}
	if got := invocations.Load(); got != 1 {
		t.Fatalf("local invocations = %d, want 1", got)
	}
	close(releaseFirst)
	select {
	case completed := <-completions:
		if completed.RequestID != "request-1" || completed.StatusCode != http.StatusOK {
			t.Fatalf("first completion = %#v", completed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first completion")
	}
	stopConnector(t, connector)
}

func TestGenerationFencingCancelsOldWorkAndReconnects(t *testing.T) {
	oldCancelled := make(chan struct{})
	completion := make(chan completeRequest, 2)
	var connects atomic.Int32
	var generationOnePolls atomic.Int32
	var generationTwoPolls atomic.Int32
	client := httpClientFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/agent-gateway/v1/connect":
			attempt := connects.Add(1)
			return jsonHTTPResponse(http.StatusOK, connectResponse{SessionID: "session-" + string(rune('0'+attempt)), Generation: int64(attempt), PollTimeoutMS: 1000}), nil
		case "/agent-gateway/v1/poll":
			var payload pollRequest
			decodeRequestJSON(t, request, &payload)
			switch payload.Generation {
			case 1:
				if generationOnePolls.Add(1) == 1 {
					return jsonHTTPResponse(http.StatusOK, requestFrame("old-request", "old")), nil
				}
				return emptyHTTPResponse(http.StatusConflict), nil
			case 2:
				if generationTwoPolls.Add(1) == 1 {
					return jsonHTTPResponse(http.StatusOK, requestFrame("new-request", "new")), nil
				}
				<-request.Context().Done()
				return nil, request.Context().Err()
			default:
				t.Fatalf("unexpected poll generation %d", payload.Generation)
				return nil, nil
			}
		case "/agent-gateway/v1/complete":
			var payload completeRequest
			decodeRequestJSON(t, request, &payload)
			completion <- payload
			return emptyHTTPResponse(http.StatusNoContent), nil
		default:
			t.Fatalf("unexpected path %q", request.URL.Path)
			return nil, nil
		}
	})
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		contents, _ := io.ReadAll(request.Body)
		if string(contents) == "old" {
			<-request.Context().Done()
			close(oldCancelled)
			writer.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		writer.WriteHeader(http.StatusAccepted)
	})
	connector := newTestConnector(t, RuntimeCodex, 1, client, handler, staticTokenSource())
	startConnector(t, connector)
	waitChannel(t, oldCancelled, "old generation cancellation")

	select {
	case got := <-completion:
		if got.Generation != 2 || got.RequestID != "new-request" || got.StatusCode != http.StatusAccepted {
			t.Fatalf("unexpected completion after fencing: %#v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for new generation completion")
	}
	select {
	case extra := <-completion:
		t.Fatalf("old generation produced completion: %#v", extra)
	case <-time.After(100 * time.Millisecond):
	}
	if got := connector.Status().State; got != basetransport.StateReady {
		t.Fatalf("Status().State = %q, want ready", got)
	}
	stopConnector(t, connector)
}

func TestAmbiguousCompletionIsNotRetriedOrRedispatched(t *testing.T) {
	completeAttempt := make(chan struct{}, 1)
	var polls atomic.Int32
	var invocations atomic.Int32
	var completions atomic.Int32
	client := httpClientFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/agent-gateway/v1/connect":
			return jsonHTTPResponse(http.StatusOK, connectResponse{SessionID: "session-1", Generation: 1, PollTimeoutMS: 1000}), nil
		case "/agent-gateway/v1/poll":
			if polls.Add(1) <= 2 {
				return jsonHTTPResponse(http.StatusOK, requestFrame("same-request", "payload")), nil
			}
			<-request.Context().Done()
			return nil, request.Context().Err()
		case "/agent-gateway/v1/complete":
			completions.Add(1)
			completeAttempt <- struct{}{}
			return nil, errors.New("ambiguous network failure")
		default:
			t.Fatalf("unexpected path %q", request.URL.Path)
			return nil, nil
		}
	})
	handler := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		invocations.Add(1)
		writer.WriteHeader(http.StatusOK)
	})
	connector := newTestConnector(t, RuntimeCodex, 1, client, handler, staticTokenSource())
	startConnector(t, connector)
	waitChannel(t, completeAttempt, "ambiguous completion attempt")
	time.Sleep(50 * time.Millisecond)
	if got := invocations.Load(); got != 1 {
		t.Fatalf("local invocations = %d, want 1", got)
	}
	if got := completions.Load(); got != 1 {
		t.Fatalf("completion attempts = %d, want 1", got)
	}
	stopConnector(t, connector)
}

func TestTransientPollFailureBacksOffAndRecoversWithoutNewGeneration(t *testing.T) {
	recoveredPoll := make(chan struct{})
	var connects atomic.Int32
	var polls atomic.Int32
	client := httpClientFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/agent-gateway/v1/connect":
			connects.Add(1)
			return jsonHTTPResponse(http.StatusOK, connectResponse{SessionID: "session-1", Generation: 1, PollTimeoutMS: 1000}), nil
		case "/agent-gateway/v1/poll":
			switch polls.Add(1) {
			case 1:
				return emptyHTTPResponse(http.StatusServiceUnavailable), nil
			case 2:
				close(recoveredPoll)
				return emptyHTTPResponse(http.StatusNoContent), nil
			default:
				<-request.Context().Done()
				return nil, request.Context().Err()
			}
		default:
			t.Fatalf("unexpected path %q", request.URL.Path)
			return nil, nil
		}
	})
	connector := newTestConnector(t, RuntimeCodex, 1, client, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), staticTokenSource())
	startConnector(t, connector)
	waitChannel(t, recoveredPoll, "poll recovery")
	waitForState(t, connector, basetransport.StateReady)
	if got := connects.Load(); got != 1 {
		t.Fatalf("connect attempts = %d, want one session-preserving reconnect", got)
	}
	stopConnector(t, connector)
}

func TestConnectorRejectsUnsafeFramesBeforeLocalDispatch(t *testing.T) {
	connector := newTestConnector(t, RuntimeCodex, 1, httpClientFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("unused")
	}), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("unsafe frame reached local handler")
	}), staticTokenSource())

	tests := map[string]pollFrame{
		"authorization": withFrameHeader(requestFrame("request-1", "body"), "Authorization", "Bearer external-token"),
		"cookie":        withFrameHeader(requestFrame("request-2", "body"), "Cookie", "private=value"),
		"unknown path":  withFramePath(requestFrame("request-3", "body"), "/codex/v1/invoke?query=1"),
		"far deadline":  withFrameDeadline(requestFrame("request-4", "body"), time.Now().Add(maxLocalTimeout+time.Minute).UnixMilli()),
		"large body":    withFrameBody(requestFrame("request-5", "body"), bytes.Repeat([]byte{'x'}, maxPayloadBytes+1)),
		"large header":  withFrameHeader(requestFrame("request-6", "body"), "X-A2A-Extensions", strings.Repeat("x", maxHeaderValueBytes+1)),
	}
	for name, frame := range tests {
		t.Run(name, func(t *testing.T) {
			if err := connector.validateFrame(&frame); err == nil {
				t.Fatal("validateFrame() accepted unsafe frame")
			}
		})
	}
}

func TestConcurrentStatusAndStopAreRaceSafe(t *testing.T) {
	client := httpClientFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == "/agent-gateway/v1/connect" {
			return jsonHTTPResponse(http.StatusOK, connectResponse{SessionID: "session-1", Generation: 1, PollTimeoutMS: 1000}), nil
		}
		<-request.Context().Done()
		return nil, request.Context().Err()
	})
	connector := newTestConnector(t, RuntimeClaude, 1, client, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), staticTokenSource())
	startConnector(t, connector)

	var group sync.WaitGroup
	for range 20 {
		group.Add(1)
		go func() {
			defer group.Done()
			for range 100 {
				_ = connector.Status()
			}
		}()
	}
	for range 5 {
		group.Add(1)
		go func() {
			defer group.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := connector.Stop(ctx); err != nil {
				t.Errorf("Stop() error = %v", err)
			}
		}()
	}
	group.Wait()
	if got := connector.Status().State; got != basetransport.StateStopped {
		t.Fatalf("Status().State = %q, want stopped", got)
	}
}

func newTestConnector(t *testing.T, runtime Runtime, concurrency int, client HTTPClient, handler http.Handler, tokens TokenSource) *connector {
	t.Helper()
	factory, err := NewTransport(Config{
		Runtime:        runtime,
		MaxConcurrency: concurrency,
		Handler:        handler,
		TokenSource:    tokens,
		HTTPClient:     client,
	})
	if err != nil {
		t.Fatal(err)
	}
	factory.backoffMin = time.Millisecond
	factory.backoffMax = 5 * time.Millisecond
	base, err := factory.NewConnector(basetransport.ConnectorConfig{
		Cluster: basetransport.ClusterProfile{
			ID:           "cluster-1",
			ControlPlane: "https://control.example.test/api",
			Connector: basetransport.ConnectorProfile{
				Transport: basetransport.TransportReverseHTTPS,
				Endpoint:  "https://gateway.example.test/agent-gateway",
			},
		},
		Identity: basetransport.SlotIdentity{
			Device: basetransport.DeviceIdentity{ID: "device-1"},
			ID:     "slot-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return base.(*connector)
}

func staticTokenSource() TokenSource {
	return TokenSourceFunc(func(context.Context) (string, error) { return testToken, nil })
}

func startConnector(t *testing.T, connector *connector) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := connector.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
}

func stopConnector(t *testing.T, connector *connector) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := connector.Stop(ctx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
}

func jsonHTTPResponse(status int, payload any) *http.Response {
	contents, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(contents)),
	}
}

func emptyHTTPResponse(status int) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(nil))}
}

func decodeRequestJSON(t *testing.T, request *http.Request, destination any) {
	t.Helper()
	if err := json.NewDecoder(request.Body).Decode(destination); err != nil {
		t.Fatalf("decode request: %v", err)
	}
}

func requestFrame(identifier, body string) pollFrame {
	return pollFrame{
		Type:              "request",
		RequestID:         identifier,
		Method:            http.MethodPost,
		Path:              "/codex/v1/invoke",
		Headers:           http.Header{"Content-Type": []string{"application/json"}},
		Body:              []byte(body),
		DeadlineUnixMilli: time.Now().Add(time.Minute).UnixMilli(),
	}
}

func withFrameHeader(frame pollFrame, name, value string) pollFrame {
	frame.Headers = frame.Headers.Clone()
	frame.Headers.Set(name, value)
	return frame
}

func withFramePath(frame pollFrame, value string) pollFrame {
	frame.Path = value
	return frame
}

func withFrameDeadline(frame pollFrame, value int64) pollFrame {
	frame.DeadlineUnixMilli = value
	return frame
}

func withFrameBody(frame pollFrame, value []byte) pollFrame {
	frame.Body = value
	return frame
}

func waitChannel(t *testing.T, channel <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-channel:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func waitForState(t *testing.T, connector *connector, want basetransport.ConnectorState) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if connector.Status().State == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("connector state = %q, want %q", connector.Status().State, want)
}
