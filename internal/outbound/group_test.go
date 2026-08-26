package outbound

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	basetransport "github.com/pilprod/yourown-chat-local-agent-host/internal/transport"
)

type clientFunc func(*http.Request) (*http.Response, error)

func (function clientFunc) Do(request *http.Request) (*http.Response, error) {
	return function(request)
}

func TestGroupStartsOnlyAvailableRuntimesAndStopsThem(t *testing.T) {
	config := testConfig(t)
	var mutex sync.Mutex
	connected := map[string]int{}
	client := clientFunc(func(request *http.Request) (*http.Response, error) {
		if got, want := request.Header.Get("Authorization"), "Bearer "+strings.Repeat("c", 32); got != want {
			t.Error("connector request did not use the token-file credential")
		}
		switch request.URL.Path {
		case "/external-agent/v1/connect":
			var payload struct {
				Runtime string `json:"runtime"`
			}
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			mutex.Lock()
			connected[payload.Runtime]++
			mutex.Unlock()
			return jsonResponse(http.StatusOK, map[string]any{
				"session_id":      payload.Runtime + "-session",
				"generation":      1,
				"poll_timeout_ms": 1000,
			}), nil
		case "/external-agent/v1/poll":
			<-request.Context().Done()
			return nil, request.Context().Err()
		default:
			t.Errorf("unexpected connector path %q", request.URL.Path)
			return nil, context.Canceled
		}
	})
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("internal handler ran without a broker request")
	})
	group, err := newGroup(config, handler, []string{"codex", "claude", "codex"}, client)
	if err != nil {
		t.Fatal(err)
	}
	if got := group.Runtimes(); len(got) != 2 || got[0] != "claude" || got[1] != "codex" {
		t.Fatalf("Runtimes() = %#v", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := group.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	mutex.Lock()
	if connected["codex"] != 1 || connected["claude"] != 1 || len(connected) != 2 {
		t.Fatalf("connected runtimes = %#v", connected)
	}
	mutex.Unlock()
	if err := group.Stop(ctx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := group.Stop(ctx); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
}

func TestGroupRollsBackConnectorsAfterPartialStartup(t *testing.T) {
	config := testConfig(t)
	client := clientFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/external-agent/v1/connect":
			var payload struct {
				Runtime string `json:"runtime"`
			}
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if payload.Runtime == "codex" {
				return jsonResponse(http.StatusUnauthorized, map[string]string{"error": "unauthorized"}), nil
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"session_id":      payload.Runtime + "-session",
				"generation":      1,
				"poll_timeout_ms": 1000,
			}), nil
		case "/external-agent/v1/poll":
			<-request.Context().Done()
			return nil, request.Context().Err()
		default:
			return nil, context.Canceled
		}
	})
	group, err := newGroup(config, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), []string{"claude", "codex"}, client)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := group.Start(ctx); err == nil {
		t.Fatal("Start() succeeded after one runtime authentication failed")
	}
	if got := group.connectors[0].Status().State; got != basetransport.StateStopped {
		t.Fatalf("first connector state = %q, want stopped after rollback", got)
	}
}

func TestGroupStopsConnectorWhoseStartReturnsError(t *testing.T) {
	startErr := errors.New("startup context cancelled")
	failing := &stopRequiredConnector{startErr: startErr}
	group := &Group{
		connectors: []basetransport.Connector{failing},
		runtimes:   []string{"codex"},
	}

	err := group.Start(context.Background())
	if err == nil || !errors.Is(err, startErr) {
		t.Fatalf("Start() error = %v", err)
	}
	if !failing.wasStopped() {
		t.Fatal("connector that returned a startup error was not stopped")
	}
}

func testConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		Connector: basetransport.ConnectorConfig{
			Cluster: basetransport.ClusterProfile{
				ID:           "cluster-1",
				ControlPlane: "https://control.example.test/api",
				Connector: basetransport.ConnectorProfile{
					Transport: basetransport.TransportReverseHTTPS,
					Endpoint:  "https://gateway.example.test/external-agent",
				},
			},
			Identity: basetransport.SlotIdentity{
				Device: basetransport.DeviceIdentity{ID: "device-1"},
				ID:     "agent-01",
			},
		},
		MaxConcurrency: 1,
		TokenFile:      writeConnectorToken(t, 0o600),
	}
}

func jsonResponse(status int, payload any) *http.Response {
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

type stopRequiredConnector struct {
	mu       sync.Mutex
	startErr error
	stopped  bool
}

func (connector *stopRequiredConnector) Start(context.Context) error {
	connector.mu.Lock()
	defer connector.mu.Unlock()
	connector.stopped = false
	return connector.startErr
}

func (connector *stopRequiredConnector) Stop(context.Context) error {
	connector.mu.Lock()
	connector.stopped = true
	connector.mu.Unlock()
	return nil
}

func (connector *stopRequiredConnector) Status() basetransport.ConnectorStatus {
	connector.mu.Lock()
	defer connector.mu.Unlock()
	state := basetransport.StateFailed
	if connector.stopped {
		state = basetransport.StateStopped
	}
	return basetransport.ConnectorStatus{State: state, ChangedAt: time.Now().UTC()}
}

func (connector *stopRequiredConnector) wasStopped() bool {
	connector.mu.Lock()
	defer connector.mu.Unlock()
	return connector.stopped
}
