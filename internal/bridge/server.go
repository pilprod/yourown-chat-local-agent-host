package bridge

import (
	"context"
	"crypto/subtle"
	"fmt"
	"iter"
	"net/http"
	"strings"

	legacya2a "github.com/a2aproject/a2a-go/a2a"
	legacysrv "github.com/a2aproject/a2a-go/a2asrv"
	a2a "github.com/a2aproject/a2a-go/v2/a2a"
	a2av0 "github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	a2asrv "github.com/a2aproject/a2a-go/v2/a2asrv"
)

type Server struct {
	handler http.Handler
}

const (
	maxRequestBodyBytes = 2 << 20
	maxConcurrentTurns  = 1
)

func NewServer(cfg Config) (*Server, error) {
	workspace, err := resolveWorkspace(cfg.Workspace)
	if err != nil {
		return nil, err
	}
	cfg.Workspace = workspace

	store, err := loadSessionStore(cfg.StateFile)
	if err != nil {
		return nil, err
	}

	adapters := map[string]AgentAdapter{}
	var unavailable []string
	if codex, codexErr := newCodexAdapter(cfg); codexErr == nil {
		adapters["codex"] = codex
	} else {
		unavailable = append(unavailable, "codex: "+codexErr.Error())
	}
	if claude, claudeErr := newClaudeAdapter(cfg); claudeErr == nil {
		adapters["claude"] = claude
	} else {
		unavailable = append(unavailable, "claude: "+claudeErr.Error())
	}
	if len(adapters) == 0 {
		return nil, fmt.Errorf("no local agent CLI is available (%s)", strings.Join(unavailable, "; "))
	}
	return newServerWithAdapters(cfg, store, adapters), nil
}

func newServerWithAdapters(cfg Config, store *sessionStore, adapters map[string]AgentAdapter) *Server {
	mux := http.NewServeMux()
	limiter := make(chan struct{}, maxConcurrentTurns)
	mux.HandleFunc("/healthz", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("ok\n"))
	})

	for name, adapter := range adapters {
		executor := &agentExecutor{name: name, adapter: adapter, sessions: store, turnTimeout: cfg.TurnTimeout, limiter: limiter}
		prefix := "/" + name

		// Keep the original v0.3 endpoint for local compatibility while exposing
		// a native A2A v1 endpoint for kagent RemoteAgent discovery.
		legacyHandler := legacysrv.NewHandler(executor)
		legacyCard := legacyAgentCard(name, cfg.PublicBaseURL+prefix+"/invoke")
		mux.Handle(prefix+"/invoke", legacysrv.NewJSONRPCHandler(legacyHandler))
		mux.Handle(prefix+legacysrv.WellKnownAgentCardPath, legacysrv.NewStaticAgentCardHandler(legacyCard))

		v1Prefix := prefix + "/v1"
		v1Handler := a2asrv.NewHandler(&v1Executor{AgentExecutor: a2av0.NewAgentExecutor(executor)})
		v1Card := agentCardV1(name, cfg.PublicBaseURL+v1Prefix+"/invoke", cfg.BearerToken != "")
		mux.Handle(v1Prefix+"/invoke", a2asrv.NewJSONRPCHandler(v1Handler))
		mux.Handle(v1Prefix+a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(v1Card))
	}

	return &Server{handler: withRequestBodyLimit(withBearerToken(mux, cfg.BearerToken))}
}

// v1Executor adds the initial Task required by the v1 server before forwarding
// events from the SDK's legacy-executor adapter. The legacy server creates this
// task outside AgentExecutor, so the compatibility adapter cannot infer it.
type v1Executor struct {
	a2asrv.AgentExecutor
}

func (e *v1Executor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx.StoredTask == nil {
			if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
				return
			}
		}
		for event, err := range e.AgentExecutor.Execute(ctx, execCtx) {
			if !yield(event, err) {
				return
			}
		}
	}
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

func legacyAgentCard(name, invokeURL string) *legacya2a.AgentCard {
	displayName := strings.ToUpper(name[:1]) + name[1:]
	return &legacya2a.AgentCard{
		Name:               displayName + " Local Agent",
		Description:        fmt.Sprintf("Exposes the authenticated %s coding agent on the user's machine over A2A.", displayName),
		URL:                invokeURL,
		ProtocolVersion:    "0.3.0",
		Version:            "0.1.0",
		PreferredTransport: legacya2a.TransportProtocolJSONRPC,
		DefaultInputModes:  []string{"text"},
		DefaultOutputModes: []string{"text"},
		Capabilities:       legacya2a.AgentCapabilities{Streaming: false, StateTransitionHistory: true},
		Skills: []legacya2a.AgentSkill{{
			ID:          name + "-workspace-agent",
			Name:        displayName + " workspace agent",
			Description: "Analyze a task, exchange findings with other agents, and work inside the configured workspace.",
			Tags:        []string{"coding", "analysis", "a2a", "local-agent-host"},
			Examples:    []string{"Inspect the current implementation and report the key constraints."},
		}},
	}
}

func agentCardV1(name, invokeURL string, bearerProtected bool) *a2a.AgentCard {
	displayName := strings.ToUpper(name[:1]) + name[1:]
	card := &a2a.AgentCard{
		Name:        displayName + " Local Agent",
		Description: fmt.Sprintf("Exposes the authenticated %s coding agent on the user's machine over A2A.", displayName),
		Version:     "0.2.0",
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface(invokeURL, a2a.TransportProtocolJSONRPC),
		},
		Capabilities:       a2a.AgentCapabilities{Streaming: false},
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Skills: []a2a.AgentSkill{{
			ID:          name + "-workspace-agent",
			Name:        displayName + " workspace agent",
			Description: "Analyze a task and work inside the configured workspace.",
			Tags:        []string{"coding", "analysis", "a2a", "local-agent-host"},
			Examples:    []string{"Inspect the current implementation and report the key constraints."},
		}},
	}
	if bearerProtected {
		const schemeName a2a.SecuritySchemeName = "bearerAuth"
		card.SecuritySchemes = a2a.NamedSecuritySchemes{
			schemeName: a2a.HTTPAuthSecurityScheme{Scheme: "Bearer", Description: "Agent Host bearer token"},
		}
		card.SecurityRequirements = a2a.SecurityRequirementsOptions{
			a2a.SecurityRequirements{schemeName: a2a.SecuritySchemeScopes{}},
		}
	}
	return card
}

func withRequestBodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Body != nil {
			if request.ContentLength > maxRequestBodyBytes {
				http.Error(writer, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			request.Body = http.MaxBytesReader(writer, request.Body, maxRequestBodyBytes)
		}
		next.ServeHTTP(writer, request)
	})
}

func withBearerToken(next http.Handler, token string) http.Handler {
	if token == "" {
		return next
	}
	expected := []byte("Bearer " + token)
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/healthz" {
			next.ServeHTTP(writer, request)
			return
		}
		provided := []byte(request.Header.Get("Authorization"))
		if len(provided) != len(expected) || subtle.ConstantTimeCompare(provided, expected) != 1 {
			writer.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(writer, request)
	})
}
