package bridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	a2av0 "github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	a2agrpc "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
)

const (
	managedConfigVersion   = "v2"
	managedMaxConfigSize   = 96 << 10
	managedDefaultSpeed    = "standard"
	managedReadinessHeader = "X-YourOwn-Chat-Readiness-Token"
)

var (
	managedTemplateNamePattern   = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9.]*[a-z0-9])?$`)
	managedReadinessTokenPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	managedActivationPattern     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ManagedRuntimeConfig is the validated, credential-free child-runtime view
// of one immutable kagent coding revision. Provider authentication continues
// to belong to the CLI homes selected by the local owner.
type ManagedRuntimeConfig struct {
	Runtime              string
	Template             string
	Instruction          string
	Model                string
	Effort               string
	Speed                string
	Workspace            string
	StateFile            string
	CodexBinary          string
	ClaudeBinary         string
	CodexSandbox         string
	ClaudePermissionMode string
	ReadinessToken       string
	Activation           string
}

type managedPortableConfig struct {
	Version string               `json:"version"`
	Runtime string               `json:"runtime"`
	Root    managedPortableAgent `json:"root"`
}

type managedPortableAgent struct {
	TemplateName string               `json:"templateName"`
	Description  string               `json:"description,omitempty"`
	Instruction  string               `json:"instruction,omitempty"`
	Model        managedPortableModel `json:"model"`
	MCPGrants    []json.RawMessage    `json:"mcpGrants,omitempty"`
	Skills       []json.RawMessage    `json:"skills,omitempty"`
	Plugins      []json.RawMessage    `json:"plugins,omitempty"`
	SharedAgents []json.RawMessage    `json:"sharedAgents,omitempty"`
}

type managedPortableModel struct {
	Provider        string `json:"provider"`
	Name            string `json:"name"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	ServiceTier     string `json:"serviceTier,omitempty"`
}

// DecodeManagedRuntimeConfig validates the exact child process inputs before
// any provider CLI is discovered or started. Unsupported declarative inputs
// fail closed until their local materializers exist.
func DecodeManagedRuntimeConfig(configJSON, agentCardJSON []byte, workspace, stateFile string) (ManagedRuntimeConfig, error) {
	if len(configJSON) == 0 || len(configJSON) > managedMaxConfigSize || !utf8.Valid(configJSON) {
		return ManagedRuntimeConfig{}, fmt.Errorf("managed coding config is invalid")
	}
	if err := rejectDuplicateJSONMembers(configJSON); err != nil {
		return ManagedRuntimeConfig{}, fmt.Errorf("managed coding config is invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(configJSON))
	decoder.DisallowUnknownFields()
	var portable managedPortableConfig
	if err := decoder.Decode(&portable); err != nil {
		return ManagedRuntimeConfig{}, fmt.Errorf("managed coding config is invalid")
	}
	if err := requireManagedJSONEOF(decoder); err != nil {
		return ManagedRuntimeConfig{}, fmt.Errorf("managed coding config is invalid")
	}
	canonical, err := json.Marshal(portable)
	if err != nil || !bytes.Equal(canonical, configJSON) {
		return ManagedRuntimeConfig{}, fmt.Errorf("managed coding config must be canonical JSON")
	}
	if portable.Version != managedConfigVersion || (portable.Runtime != "codex" && portable.Runtime != "claude") {
		return ManagedRuntimeConfig{}, fmt.Errorf("managed coding runtime is unsupported")
	}
	if len(portable.Root.TemplateName) > 253 || !managedTemplateNamePattern.MatchString(portable.Root.TemplateName) {
		return ManagedRuntimeConfig{}, fmt.Errorf("managed coding template identity is invalid")
	}
	if len(portable.Root.MCPGrants) != 0 || len(portable.Root.Skills) != 0 || len(portable.Root.Plugins) != 0 || len(portable.Root.SharedAgents) != 0 {
		return ManagedRuntimeConfig{}, fmt.Errorf("managed coding declarative input is not materialized locally")
	}
	wantProvider := "OpenAI"
	if portable.Runtime == "claude" {
		wantProvider = "Anthropic"
	}
	if portable.Root.Model.Provider != wantProvider || unsafeManagedIdentifier(portable.Root.Model.Name, 256) {
		return ManagedRuntimeConfig{}, fmt.Errorf("managed coding model is invalid")
	}
	if portable.Runtime == "claude" && (portable.Root.Model.ReasoningEffort != "" || portable.Root.Model.ServiceTier != "") {
		return ManagedRuntimeConfig{}, fmt.Errorf("managed Claude reasoning effort and service tier are unsupported")
	}
	if portable.Runtime == "codex" && portable.Root.Model.ReasoningEffort != "" {
		allowed := map[string]struct{}{"none": {}, "minimal": {}, "low": {}, "medium": {}, "high": {}, "xhigh": {}, "max": {}, "ultra": {}}
		if _, ok := allowed[portable.Root.Model.ReasoningEffort]; !ok {
			return ManagedRuntimeConfig{}, fmt.Errorf("managed Codex reasoning effort is invalid")
		}
	}
	if portable.Runtime == "codex" && portable.Root.Model.ServiceTier != "" && portable.Root.Model.ServiceTier != "fast" {
		return ManagedRuntimeConfig{}, fmt.Errorf("managed Codex service tier is invalid")
	}
	if err := validateManagedAgentCard(agentCardJSON); err != nil {
		return ManagedRuntimeConfig{}, err
	}
	resolvedWorkspace, err := resolveWorkspace(workspace)
	if err != nil {
		return ManagedRuntimeConfig{}, err
	}
	if stateFile == "" || !filepath.IsAbs(stateFile) || filepath.Clean(stateFile) != stateFile {
		return ManagedRuntimeConfig{}, fmt.Errorf("managed runtime state file must be an absolute normalized path")
	}
	speed := managedDefaultSpeed
	if portable.Root.Model.ServiceTier == "fast" {
		speed = "fast"
	}
	return ManagedRuntimeConfig{
		Runtime: portable.Runtime, Template: portable.Root.TemplateName, Instruction: portable.Root.Instruction,
		Model: portable.Root.Model.Name, Effort: portable.Root.Model.ReasoningEffort, Speed: speed,
		Workspace: resolvedWorkspace, StateFile: stateFile,
	}, nil
}

func validateManagedAgentCard(raw []byte) error {
	if len(raw) == 0 || len(raw) > 64<<10 || !utf8.Valid(raw) || bytes.IndexAny(raw, "\x00\r\n") >= 0 {
		return fmt.Errorf("managed runtime Agent Card is invalid")
	}
	if err := rejectDuplicateJSONMembers(raw); err != nil {
		return fmt.Errorf("managed runtime Agent Card is invalid")
	}
	var card a2atype.AgentCard
	if err := json.Unmarshal(raw, &card); err != nil || card.Name == "" || len(card.SupportedInterfaces) == 0 {
		return fmt.Errorf("managed runtime Agent Card is invalid")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil || !bytes.Equal(compact.Bytes(), raw) {
		return fmt.Errorf("managed runtime Agent Card must be compact JSON")
	}
	return nil
}

func unsafeManagedIdentifier(value string, maximum int) bool {
	return value == "" || len(value) > maximum || strings.IndexFunc(value, func(character rune) bool {
		return unicode.IsControl(character) || unicode.IsSpace(character)
	}) >= 0
}

func requireManagedJSONEOF(decoder *json.Decoder) error {
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("multiple JSON values")
	}
	return nil
}

func rejectDuplicateJSONMembers(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 32 {
			return fmt.Errorf("JSON nesting is too deep")
		}
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delimiter, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delimiter {
		case '{':
			seen := map[string]struct{}{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok {
					return fmt.Errorf("invalid JSON object key")
				}
				if _, duplicate := seen[name]; duplicate {
					return fmt.Errorf("duplicate JSON object key")
				}
				seen[name] = struct{}{}
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
			_, err := decoder.Token()
			return err
		case '[':
			for decoder.More() {
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
			_, err := decoder.Token()
			return err
		default:
			return fmt.Errorf("invalid JSON delimiter")
		}
	}
	if err := walk(0); err != nil {
		return err
	}
	return requireManagedJSONEOF(decoder)
}

// ManagedRuntimeServer exposes only private A2A gRPC and readiness on one h2c
// listener. It has no public JSON-RPC endpoint or bearer-token surface.
type ManagedRuntimeServer struct {
	handler http.Handler
	grpc    *grpc.Server
}

func NewManagedRuntimeServer(config ManagedRuntimeConfig) (*ManagedRuntimeServer, error) {
	if !managedReadinessTokenPattern.MatchString(config.ReadinessToken) {
		return nil, fmt.Errorf("managed runtime readiness token is invalid")
	}
	if !managedActivationPattern.MatchString(config.Activation) {
		return nil, fmt.Errorf("managed runtime activation identity is invalid")
	}
	bridgeConfig := managedBridgeConfig(config)
	var adapter AgentAdapter
	var catalog executionCatalog
	var err error
	switch config.Runtime {
	case "codex":
		bridgeConfig.CodexAllowedModels = []string{config.Model}
		var codex *codexAdapter
		codex, err = newCodexAdapter(bridgeConfig)
		if err == nil {
			codex.developerInstruction = config.Instruction
			adapter, catalog = codex, codex.ExecutionCatalog()
		}
	case "claude":
		bridgeConfig.ClaudeAllowedModels = []string{config.Model}
		var claude *claudeAdapter
		claude, err = newClaudeAdapter(bridgeConfig)
		if err == nil {
			claude.systemInstruction = config.Instruction
			adapter, catalog = claude, claude.ExecutionCatalog()
		}
	default:
		err = fmt.Errorf("managed runtime provider is unsupported")
	}
	if err != nil {
		return nil, err
	}
	return newManagedRuntimeServer(config, adapter, catalog)
}

func managedBridgeConfig(config ManagedRuntimeConfig) Config {
	return Config{
		Workspace: config.Workspace, StateFile: config.StateFile, TurnTimeout: 30 * time.Minute,
		CodexBinary: config.CodexBinary, CodexSandbox: config.CodexSandbox,
		managedCodexFileCredentials: true,
		ClaudeBinary:                config.ClaudeBinary, ClaudePermissionMode: config.ClaudePermissionMode,
	}
}

func newManagedRuntimeServer(config ManagedRuntimeConfig, adapter AgentAdapter, catalog executionCatalog) (*ManagedRuntimeServer, error) {
	if adapter == nil {
		return nil, fmt.Errorf("managed runtime provider adapter is required")
	}
	if !managedReadinessTokenPattern.MatchString(config.ReadinessToken) {
		return nil, fmt.Errorf("managed runtime readiness token is invalid")
	}
	if !managedActivationPattern.MatchString(config.Activation) {
		return nil, fmt.Errorf("managed runtime activation identity is invalid")
	}
	store, err := loadSessionStore(config.StateFile)
	if err != nil {
		return nil, err
	}
	fixed := executionOptions{Model: config.Model, Effort: config.Effort, Speed: config.Speed}
	if err := catalog.validate(fixed); err != nil {
		return nil, fmt.Errorf("managed runtime model is unavailable: %w", err)
	}
	executor := &agentExecutor{
		name: config.Runtime, namespace: config.Activation, adapter: adapter,
		sessions: store, catalog: catalog, fixed: &fixed, turnTimeout: 30 * time.Minute, limiter: make(chan struct{}, maxConcurrentTurns),
	}
	handler := a2asrv.NewHandler(&v1Executor{AgentExecutor: a2av0.NewAgentExecutor(executor)})
	grpcServer := grpc.NewServer()
	a2agrpc.NewHandler(handler).RegisterWith(grpcServer)
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		writer.Header().Set(managedReadinessHeader, config.ReadinessToken)
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/", func(writer http.ResponseWriter, request *http.Request) {
		if request.ProtoMajor == 2 && strings.HasPrefix(request.Header.Get("Content-Type"), "application/grpc") {
			grpcServer.ServeHTTP(writer, request)
			return
		}
		http.NotFound(writer, request)
	})
	return &ManagedRuntimeServer{handler: h2c.NewHandler(mux, &http2.Server{}), grpc: grpcServer}, nil
}

func (server *ManagedRuntimeServer) Handler() http.Handler {
	if server == nil {
		return nil
	}
	return server.handler
}

func (server *ManagedRuntimeServer) Stop() {
	if server != nil && server.grpc != nil {
		server.grpc.Stop()
	}
}

// Keep the SDK interfaces compile-checked in this security-sensitive adapter.
var _ a2asrv.AgentExecutor = (*v1Executor)(nil)
