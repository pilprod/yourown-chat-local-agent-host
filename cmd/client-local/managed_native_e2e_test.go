package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	a2agrpc "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"github.com/agent-substrate/substrate/pkg/proto/ateapipb"
	"github.com/agent-substrate/substrate/pkg/proto/ateletpb"
	"github.com/agent-substrate/substrate/pkg/proto/externalproviderpb"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/clientlocal"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedbinding"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntime"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	e2eRegistrationUID  = "registration-01"
	e2eSlotID           = "codex-native-0000"
	e2ePolicyDigest     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	e2eGeneration       = uint64(41)
	e2eProviderResponse = "fake managed provider response"
)

var (
	e2eEnrollmentCredential = base64.RawURLEncoding.EncodeToString([]byte("test-only enrollment credential"))
	e2eRefreshCredential    = base64.RawURLEncoding.EncodeToString([]byte("test-only refresh credential"))
	e2eSessionCredential    = base64.RawURLEncoding.EncodeToString([]byte("test-only session credential"))
	e2eProviderSecretNames  = []string{
		"AGENT_HOST_BEARER_TOKEN",
		"AGENT_HOST_BEARER_TOKEN_FILE",
		"BRIDGE_BEARER_TOKEN",
		"BRIDGE_BEARER_TOKEN_FILE",
		"KAGENT_CONFIG_JSON",
		"KAGENT_AGENT_CARD_JSON",
		"YOUROWN_CHAT_MANAGED_SLOT_ID",
		"YOUROWN_CHAT_MANAGED_GENERATION",
		"YOUROWN_CHAT_MANAGED_ACTIVATION",
		"YOUROWN_CHAT_READINESS_TOKEN",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"CLAUDE_CODE_OAUTH_TOKEN",
	}
)

// TestMain turns copies of this test executable into hermetic runtime and
// provider helpers. The helpers never inspect provider credential values.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "fake-codex" {
		os.Exit(runFakeCodex(os.Args[1:]))
	}
	if filepath.Base(os.Args[0]) == "fake-claude" {
		os.Exit(runFakeClaude(os.Args[1:]))
	}
	if len(os.Args) >= 4 && slices.Equal(os.Args[1:4], []string{"managed", "runtime", "serve"}) {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		err := clientlocal.Execute(ctx, os.Args[1:], productionDependencies())
		if err != nil && !errors.Is(err, context.Canceled) {
			_ = os.WriteFile(filepath.Join(os.Getenv("HOME"), "runtime-child.error"), []byte(err.Error()), 0o600)
			os.Exit(90)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runFakeCodex(arguments []string) int {
	auditPath := filepath.Join(filepath.Dir(os.Args[0]), "fake-codex.audit")
	fail := func(reason string) int {
		_ = os.WriteFile(auditPath, []byte("error:"+reason+"\n"), 0o600)
		return 91
	}
	for _, name := range e2eProviderSecretNames {
		if _, present := os.LookupEnv(name); present {
			return fail("forbidden-environment-" + name)
		}
	}
	providerHome := os.Getenv("CODEX_HOME")
	if providerHome == "" || !filepath.IsAbs(providerHome) || providerHome == os.Getenv("HOME") {
		return fail("provider-home")
	}
	if os.Getenv("CODEX_BIN") != os.Args[0] {
		return fail("provider-executable")
	}
	if slices.Equal(arguments, []string{"debug", "models", "--bundled"}) {
		_, _ = io.WriteString(os.Stdout, `{"models":[{"slug":"gpt-test","visibility":"list","supported_reasoning_levels":[{"effort":"medium"}]}]}`)
		return 0
	}
	if len(arguments) == 0 || arguments[0] != "exec" {
		return fail("unexpected-command")
	}
	if !containsArgumentPair(arguments, "--model", "gpt-test") ||
		!containsArgumentPair(arguments, "--config", `model_reasoning_effort="medium"`) ||
		!containsArgumentPair(arguments, "--config", `service_tier="default"`) {
		return fail("execution-profile")
	}
	outputPath := argumentValue(arguments, "--output-last-message")
	if outputPath == "" {
		return fail("output-path")
	}
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		return fail("stdin")
	}
	if err := os.WriteFile(outputPath, []byte(e2eProviderResponse+"\n"), 0o600); err != nil {
		return fail("response")
	}
	if err := os.WriteFile(auditPath, []byte("provider-environment-sanitized\n"), 0o600); err != nil {
		return 91
	}
	_, _ = io.WriteString(os.Stdout, `{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}`+"\n")
	return 0
}

func runFakeClaude(arguments []string) int {
	auditPath := filepath.Join(filepath.Dir(os.Args[0]), "fake-claude.audit")
	fail := func(reason string) int {
		_ = os.WriteFile(auditPath, []byte("error:"+reason+"\n"), 0o600)
		return 92
	}
	for _, name := range e2eProviderSecretNames {
		if _, present := os.LookupEnv(name); present {
			return fail("forbidden-environment-" + name)
		}
	}
	providerHome := os.Getenv("CLAUDE_CONFIG_DIR")
	if providerHome == "" || !filepath.IsAbs(providerHome) || providerHome == os.Getenv("HOME") {
		return fail("provider-home")
	}
	if os.Getenv("CLAUDE_BIN") != os.Args[0] {
		return fail("provider-executable")
	}
	if !containsArgumentPair(arguments, "--model", "claude-test") ||
		!containsArgumentPair(arguments, "--permission-mode", "dontAsk") ||
		!containsArgumentPair(arguments, "--output-format", "json") {
		return fail("execution-profile")
	}
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		return fail("stdin")
	}
	if err := os.WriteFile(auditPath, []byte("provider-environment-sanitized\n"), 0o600); err != nil {
		return 92
	}
	response, err := json.Marshal(map[string]any{
		"result": e2eProviderResponse, "session_id": "22222222-2222-4222-8222-222222222222", "is_error": false,
	})
	if err != nil {
		return fail("response")
	}
	_, _ = os.Stdout.Write(append(response, '\n'))
	return 0
}

func containsArgumentPair(arguments []string, name, value string) bool {
	for index := 0; index+1 < len(arguments); index++ {
		if arguments[index] == name && arguments[index+1] == value {
			return true
		}
	}
	return false
}

func argumentValue(arguments []string, name string) string {
	for index := 0; index+1 < len(arguments); index++ {
		if arguments[index] == name {
			return arguments[index+1]
		}
	}
	return ""
}

// TestManagedNativeEndToEndThroughExternalProviderBroker exercises the
// client-local-v2 child runtime. The kagent-codex-v1 and kagent-claude-v1
// adapter ABIs have separate opt-in cross-repository conformance tests.
func TestManagedNativeEndToEndThroughExternalProviderBroker(t *testing.T) {
	tests := []struct {
		name               string
		runtime            string
		providerExecutable string
		configJSON         string
	}{
		{
			name: "Codex", runtime: "codex", providerExecutable: "fake-codex",
			configJSON: `{"version":"v2","runtime":"codex","root":{"templateName":"agent-one","instruction":"Stay scoped.","model":{"provider":"OpenAI","name":"gpt-test","reasoningEffort":"medium"}}}`,
		},
		{
			name: "Claude", runtime: "claude", providerExecutable: "fake-claude",
			configJSON: `{"version":"v2","runtime":"claude","root":{"templateName":"agent-one","instruction":"Stay scoped.","model":{"provider":"Anthropic","name":"claude-test"}}}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runManagedNativeEndToEnd(t, test.runtime, test.providerExecutable, []byte(test.configJSON))
		})
	}
}

func runManagedNativeEndToEnd(t *testing.T, runtimeName, providerExecutableName string, configJSON []byte) {
	t.Helper()
	for _, name := range e2eProviderSecretNames {
		t.Setenv(name, "ambient-sentinel-must-not-reach-provider-"+name)
	}
	testRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binDirectory := filepath.Join(testRoot, "trusted-bin")
	if err := os.Mkdir(binDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	testExecutable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runtimeExecutable := filepath.Join(binDirectory, "client-local-runtime")
	providerExecutable := filepath.Join(binDirectory, providerExecutableName)
	copyExecutable(t, testExecutable, runtimeExecutable)
	copyExecutable(t, testExecutable, providerExecutable)

	capacityRoot := filepath.Join(testRoot, "capacity")
	providerRoot := filepath.Join(testRoot, "provider-homes")
	slotDirectory := filepath.Join(capacityRoot, "slots", e2eSlotID)
	workspaceDirectory := filepath.Join(capacityRoot, "workspaces", e2eSlotID)
	providerHome := filepath.Join(providerRoot, e2eSlotID)
	for _, directory := range []string{
		filepath.Join(slotDirectory, "home"), workspaceDirectory, providerHome,
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	readinessPort := reserveLoopbackPort(t)
	cardJSON := managedE2EAgentCard(t)
	runRequest := managedE2ERunRequest(configJSON, cardJSON)
	broker, endpoint, caBundle, stopBroker := startManagedE2EBroker(t, runRequest)
	t.Cleanup(stopBroker)

	configPath := filepath.Join(testRoot, "managed.json")
	policyPath := filepath.Join(testRoot, "runtime-policy.json")
	profilePath := filepath.Join(testRoot, "cluster-profile.json")
	tokenPath := filepath.Join(testRoot, "enrollment-token")
	stateRoot := filepath.Join(testRoot, "registration")
	writeOwnerJSON(t, configPath, map[string]any{
		"version": "v3",
		"capacities": []any{map[string]any{
			"id": "codex-native", "runtime": runtimeName, "launcher": "native",
			"slotProfileId": "codex-native", "slots": 1, "root": capacityRoot,
		}},
	})
	writeOwnerJSON(t, policyPath, map[string]any{
		"version": "v1",
		"capacities": []any{map[string]any{
			"id": "codex-native", "launcher": "native", "runtimeContract": "client-local-v2",
			"image":        "registry.example.test/codex@sha256:" + strings.Repeat("2", 64),
			"providerHome": providerRoot, "stopTimeoutSeconds": 5,
			"native": map[string]any{
				"runtimeExecutable": runtimeExecutable, "providerExecutable": providerExecutable,
				"fixedArgs": []string{"managed", "runtime", "serve"}, "readinessPortBase": readinessPort,
			},
		}},
	})
	writeOwnerJSON(t, profilePath, map[string]any{
		"version": "v1", "id": "cluster-01", "brokerEndpoint": endpoint,
		"tls": map[string]any{"trustMode": "inline-ca", "serverName": "broker.test", "caBundlePem": string(caBundle)},
	})
	if err := os.WriteFile(tokenPath, []byte(e2eEnrollmentCredential+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	deps := productionDependencies()
	deps.Stdout = io.Discard
	deps.Stderr = io.Discard
	commonArguments := []string{
		"--config", configPath, "--runtime-policy", policyPath,
		"--cluster-profile", profilePath, "--state-root", stateRoot,
	}
	enrollArguments := append([]string{"managed", "enroll"}, commonArguments...)
	enrollArguments = append(enrollArguments, "--enrollment-token-file", tokenPath)
	if err := clientlocal.Execute(t.Context(), enrollArguments, deps); err != nil {
		t.Fatalf("managed enroll failed: %v", err)
	}

	connectContext, cancelConnect := context.WithCancel(t.Context())
	connectResult := make(chan error, 1)
	go func() {
		connectArguments := append([]string{"managed", "connect"}, commonArguments...)
		connectResult <- clientlocal.Execute(connectContext, connectArguments, deps)
	}()

	select {
	case workflowErr := <-broker.workflowDone:
		if workflowErr != nil {
			cancelConnect()
			childError, _ := os.ReadFile(filepath.Join(slotDirectory, "home", "runtime-child.error"))
			t.Fatalf("fake Broker workflow failed: %v; runtime child: %s", workflowErr, childError)
		}
	case connectErr := <-connectResult:
		cancelConnect()
		t.Fatalf("managed connect ended before Broker workflow: %v", connectErr)
	case <-time.After(30 * time.Second):
		cancelConnect()
		t.Fatal("timed out waiting for managed native Broker workflow")
	}

	audit, err := os.ReadFile(filepath.Join(binDirectory, providerExecutableName+".audit"))
	if err != nil || string(audit) != "provider-environment-sanitized\n" {
		cancelConnect()
		t.Fatalf("fake %s provider audit = %q, %v", runtimeName, audit, err)
	}
	configured, plan, policy := loadManagedE2EInputs(t, configPath, policyPath)
	if _, _, err := openIsolatedRegistrationStore(stateRoot, plan, policy); !errors.Is(err, managed.ErrRegistrationBusy) {
		cancelConnect()
		t.Fatalf("registration lease during Connect = %v, want ErrRegistrationBusy", err)
	}
	boundConfig := boundManagedE2EConfig(t, plan, policy, e2eGeneration+1)
	if _, err := managedruntime.NewSlotController(boundConfig, runner.NewOSExecutor(), managedruntime.NewLoopbackHTTPProbe()); !errors.Is(err, managedruntime.ErrSlotBusy) {
		cancelConnect()
		t.Fatalf("slot lease before Drain = %v, want ErrSlotBusy", err)
	}

	cancelConnect()
	select {
	case connectErr := <-connectResult:
		if !errors.Is(connectErr, context.Canceled) {
			t.Fatalf("managed connect shutdown = %v, want context cancellation", connectErr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("managed connect did not drain after cancellation")
	}
	select {
	case connectErr := <-broker.connectDone:
		if connectErr != nil && !errors.Is(connectErr, context.Canceled) {
			t.Fatalf("fake Broker Connect shutdown = %v", connectErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fake Broker Connect did not return")
	}

	_, registrationLease, err := openIsolatedRegistrationStore(stateRoot, plan, policy)
	if err != nil {
		t.Fatalf("registration lease after managed Connect = %v", err)
	}
	if err := registrationLease.Release(); err != nil {
		t.Fatal(err)
	}
	replacement, err := managedruntime.NewSlotController(boundConfig, runner.NewOSExecutor(), managedruntime.NewLoopbackHTTPProbe())
	if err != nil {
		t.Fatalf("slot lease after managed Drain = %v", err)
	}
	if err := replacement.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if connection, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", readinessPort), 200*time.Millisecond); err == nil {
		_ = connection.Close()
		t.Fatal("managed native runtime remained reachable after Terminate and Drain")
	}
	if configured.Version != managed.ConfigVersionV3 {
		t.Fatalf("reloaded managed config version = %q", configured.Version)
	}
}

func copyExecutable(t *testing.T, source, destination string) {
	t.Helper()
	input, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(output, input); err != nil {
		_ = output.Close()
		t.Fatal(err)
	}
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}
}

func reserveLoopbackPort(t *testing.T) uint16 {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return uint16(port)
}

func writeOwnerJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func managedE2EAgentCard(t *testing.T) []byte {
	t.Helper()
	raw, err := json.Marshal(&a2atype.AgentCard{
		Name: "agent_one", Version: "v2",
		SupportedInterfaces: []*a2atype.AgentInterface{
			a2atype.NewAgentInterface("http://127.0.0.1:80", a2atype.TransportProtocolGRPC),
		},
		DefaultInputModes: []string{"text"}, DefaultOutputModes: []string{"text"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func managedE2ERunRequest(configJSON, cardJSON []byte) *ateletpb.RunRequest {
	return &ateletpb.RunRequest{
		TargetAteomUid: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		Atespace:       "team-a", ActorName: "agent-one", ActorUid: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		ActorTemplateNamespace: "team-a", ActorTemplateName: "agent-template",
		Spec: &ateletpb.WorkloadSpec{Containers: []*ateletpb.Container{{
			Name: "kagent", Image: "registry.example.test/codex@sha256:" + strings.Repeat("2", 64),
			Env: []*ateletpb.EnvEntry{
				{Name: "KAGENT_CONFIG_JSON", Value: string(configJSON)},
				{Name: "KAGENT_AGENT_CARD_JSON", Value: string(cardJSON)},
			},
			Readyz: &ateletpb.Readyz{HttpGet: &ateletpb.HTTPGetAction{Path: "/readyz", Port: 8081}, TimeoutSeconds: 30},
		}}},
	}
}

func terminateForE2E(request *ateletpb.RunRequest) *ateletpb.TerminateRequest {
	return &ateletpb.TerminateRequest{
		TargetAteomUid: request.GetTargetAteomUid(), Atespace: request.GetAtespace(),
		ActorName: request.GetActorName(), ActorUid: request.GetActorUid(),
		ActorTemplateNamespace: request.GetActorTemplateNamespace(), ActorTemplateName: request.GetActorTemplateName(),
		Spec: request.GetSpec(),
	}
}

func loadManagedE2EInputs(t *testing.T, configPath, policyPath string) (managed.Config, managed.Plan, managedruntimepolicy.Policy) {
	t.Helper()
	configured, err := managed.LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := managed.BuildPlan(configured)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := managedruntimepolicy.Load(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	return configured, plan, policy
}

func boundManagedE2EConfig(t *testing.T, plan managed.Plan, policy managedruntimepolicy.Policy, generation uint64) managedruntime.Config {
	t.Helper()
	binder, err := managedbinding.NewRuntimeConfigBinder(policy, plan)
	if err != nil {
		t.Fatal(err)
	}
	configs, err := binder(generation)
	if err != nil || len(configs) != 1 {
		t.Fatalf("bind managed E2E config = %d configs, %v", len(configs), err)
	}
	return configs[0]
}

type managedE2EBroker struct {
	externalproviderpb.UnimplementedExternalProviderBrokerServer
	runRequest   *ateletpb.RunRequest
	policy       *externalproviderpb.SlotCapabilityPolicy
	workflowDone chan error
	connectDone  chan error
}

func startManagedE2EBroker(t *testing.T, runRequest *ateletpb.RunRequest) (*managedE2EBroker, string, []byte, func()) {
	t.Helper()
	certificate, caBundle := managedE2ETLSCertificate(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12,
	})))
	broker := &managedE2EBroker{
		runRequest: runRequest,
		policy: &externalproviderpb.SlotCapabilityPolicy{
			Version: 1, Digest: e2ePolicyDigest,
			Profiles: []*externalproviderpb.SlotProfile{{
				ProfileId: "codex-native", SandboxClass: "gvisor", MaxSlots: 1,
				Capacity: &ateapipb.WorkerCapacity{CpuMilli: 1000, MemoryBytes: 1 << 30},
			}},
		},
		workflowDone: make(chan error, 1), connectDone: make(chan error, 1),
	}
	externalproviderpb.RegisterExternalProviderBrokerServer(server, broker)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = server.Serve(listener)
	}()
	stop := func() {
		server.Stop()
		_ = listener.Close()
		<-serveDone
	}
	return broker, "https://" + listener.Addr().String(), caBundle, stop
}

func managedE2ETLSCertificate(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	now := time.Now()
	_, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "managed-e2e-ca"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, caKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "broker.test"}, DNSNames: []string{"broker.test"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caTemplate, serverKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
}

func (broker *managedE2EBroker) Enroll(ctx context.Context, _ *externalproviderpb.EnrollRequest) (*externalproviderpb.EnrollResponse, error) {
	if err := requireE2EBearer(ctx, e2eEnrollmentCredential); err != nil {
		return nil, err
	}
	return &externalproviderpb.EnrollResponse{
		RegistrationUid: e2eRegistrationUID, RefreshCredential: []byte(e2eRefreshCredential), SlotPolicy: broker.policy,
	}, nil
}

func (broker *managedE2EBroker) MintSessionToken(ctx context.Context, request *externalproviderpb.MintSessionTokenRequest) (*externalproviderpb.MintSessionTokenResponse, error) {
	if err := requireE2EBearer(ctx, e2eRefreshCredential); err != nil {
		return nil, err
	}
	if request.GetRegistrationUid() != e2eRegistrationUID {
		return nil, status.Error(codes.PermissionDenied, "registration mismatch")
	}
	return &externalproviderpb.MintSessionTokenResponse{
		SessionToken: []byte(e2eSessionCredential), ExpiresAt: timestamppb.New(time.Now().Add(5 * time.Minute)), SlotPolicy: broker.policy,
	}, nil
}

func requireE2EBearer(ctx context.Context, credential string) error {
	incoming, ok := metadata.FromIncomingContext(ctx)
	values := incoming.Get("authorization")
	if !ok || len(values) != 1 || values[0] != "Bearer "+credential {
		return status.Error(codes.Unauthenticated, "authorization rejected")
	}
	return nil
}

func (broker *managedE2EBroker) Connect(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]) (resultErr error) {
	defer func() { broker.connectDone <- resultErr }()
	if err := requireE2EBearer(stream.Context(), e2eSessionCredential); err != nil {
		broker.workflowDone <- err
		return err
	}
	helloFrame, err := stream.Recv()
	if err != nil {
		broker.workflowDone <- err
		return err
	}
	hello := helloFrame.GetHello()
	if helloFrame.GetSessionGeneration() != 0 || hello == nil || hello.GetRegistrationUid() != e2eRegistrationUID ||
		hello.GetProtocolVersion() != 3 || hello.GetSlotPolicyDigest() != e2ePolicyDigest || len(hello.GetSlots()) != 1 ||
		hello.GetSlots()[0].GetSlotId() != e2eSlotID || hello.GetSlots()[0].GetProfileId() != "codex-native" {
		err := status.Error(codes.InvalidArgument, "invalid Connect hello")
		broker.workflowDone <- err
		return err
	}
	session := newManagedE2EBrokerSession(stream, e2eGeneration, 64<<10)
	if err := session.send(&externalproviderpb.ServerFrame{
		SessionGeneration: e2eGeneration,
		Frame:             &externalproviderpb.ServerFrame_Ready{Ready: &externalproviderpb.ConnectReady{MaxOpenChannels: 4, MaxDataBytes: 64 << 10}},
	}); err != nil {
		broker.workflowDone <- err
		return err
	}
	go session.receive()
	workflowErr := broker.runWorkflow(stream.Context(), session)
	broker.workflowDone <- workflowErr
	if workflowErr != nil {
		return workflowErr
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func (broker *managedE2EBroker) runWorkflow(ctx context.Context, session *managedE2EBrokerSession) error {
	workflowCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	execution, err := session.open(workflowCtx, 2, externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC, e2eSlotID)
	if err != nil {
		return fmt.Errorf("open EXECUTION_GRPC: %w", err)
	}
	herderConnection, err := grpc.NewClient(
		"passthrough:///managed-herder",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(singleConnectionDialer(execution)),
		grpc.WithDisableRetry(),
	)
	if err != nil {
		return fmt.Errorf("create Herder client: %w", err)
	}
	defer herderConnection.Close()
	herder := ateletpb.NewAteomHerderClient(herderConnection)
	if _, err := herder.Run(workflowCtx, broker.runRequest); err != nil {
		return fmt.Errorf("Herder Run: %w", err)
	}

	ingress, err := session.open(workflowCtx, 4, externalproviderpb.ChannelKind_CHANNEL_KIND_ACTOR_INGRESS, e2eSlotID)
	if err != nil {
		return fmt.Errorf("open ACTOR_INGRESS: %w", err)
	}
	agentClient, err := a2aclient.NewFromEndpoints(workflowCtx, []*a2atype.AgentInterface{{
		URL: "passthrough:///managed-runtime", ProtocolBinding: a2atype.TransportProtocolGRPC, ProtocolVersion: a2atype.Version,
	}}, a2agrpc.WithGRPCTransport(
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(singleConnectionDialer(ingress)),
	))
	if err != nil {
		return fmt.Errorf("create Actor ingress client: %w", err)
	}
	message := a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("hermetic managed prompt"))
	message.ID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	message.ContextID = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	result, sendErr := agentClient.SendMessage(workflowCtx, &a2atype.SendMessageRequest{Message: message})
	destroyErr := agentClient.Destroy()
	if sendErr != nil {
		return fmt.Errorf("Actor ingress SendMessage: %w", sendErr)
	}
	if destroyErr != nil {
		return fmt.Errorf("destroy Actor ingress client: %w", destroyErr)
	}
	task, ok := result.(*a2atype.Task)
	if !ok || task.Status.State != a2atype.TaskStateCompleted || len(task.Artifacts) != 1 ||
		len(task.Artifacts[0].Parts) != 1 || task.Artifacts[0].Parts[0].Text() != e2eProviderResponse {
		return fmt.Errorf("Actor ingress returned an unexpected result")
	}
	if _, err := herder.Terminate(workflowCtx, terminateForE2E(broker.runRequest)); err != nil {
		return fmt.Errorf("Herder Terminate: %w", err)
	}
	return nil
}

func singleConnectionDialer(connection net.Conn) func(context.Context, string) (net.Conn, error) {
	var once sync.Once
	return func(context.Context, string) (net.Conn, error) {
		var selected net.Conn
		once.Do(func() { selected = connection })
		if selected == nil {
			return nil, net.ErrClosed
		}
		return selected, nil
	}
}

type managedE2EBrokerSession struct {
	stream     grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame]
	generation uint64
	maxData    int
	sendMu     sync.Mutex
	mu         sync.Mutex
	channels   map[uint64]*managedE2EBrokerChannel
	done       chan struct{}
	err        error
}

func newManagedE2EBrokerSession(stream grpc.BidiStreamingServer[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame], generation uint64, maxData int) *managedE2EBrokerSession {
	return &managedE2EBrokerSession{
		stream: stream, generation: generation, maxData: maxData,
		channels: make(map[uint64]*managedE2EBrokerChannel), done: make(chan struct{}),
	}
}

func (session *managedE2EBrokerSession) send(frame *externalproviderpb.ServerFrame) error {
	session.sendMu.Lock()
	defer session.sendMu.Unlock()
	return session.stream.Send(frame)
}

func (session *managedE2EBrokerSession) open(ctx context.Context, channelID uint64, kind externalproviderpb.ChannelKind, slotID string) (*managedE2EBrokerChannel, error) {
	channel := newManagedE2EBrokerChannel(session, channelID)
	session.mu.Lock()
	if _, exists := session.channels[channelID]; exists {
		session.mu.Unlock()
		return nil, fmt.Errorf("channel already exists")
	}
	session.channels[channelID] = channel
	session.mu.Unlock()
	if err := session.send(&externalproviderpb.ServerFrame{
		SessionGeneration: session.generation,
		Frame:             &externalproviderpb.ServerFrame_Open{Open: &externalproviderpb.OpenChannel{ChannelId: channelID, Kind: kind, SlotId: slotID}},
	}); err != nil {
		return nil, err
	}
	select {
	case ack := <-channel.ack:
		if ack == nil || !ack.GetAccepted() || ack.GetErrorMessage() != "" {
			return nil, fmt.Errorf("channel was rejected")
		}
		return channel, nil
	case <-session.done:
		return nil, session.failure()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (session *managedE2EBrokerSession) receive() {
	for {
		frame, err := session.stream.Recv()
		if err != nil {
			session.fail(err)
			return
		}
		if frame.GetSessionGeneration() != session.generation {
			session.fail(fmt.Errorf("client frame generation mismatch"))
			return
		}
		session.mu.Lock()
		var channel *managedE2EBrokerChannel
		switch {
		case frame.GetOpenAck() != nil:
			channel = session.channels[frame.GetOpenAck().GetChannelId()]
		case frame.GetData() != nil:
			channel = session.channels[frame.GetData().GetChannelId()]
		case frame.GetHalfClose() != nil:
			channel = session.channels[frame.GetHalfClose().GetChannelId()]
		case frame.GetReset_() != nil:
			channel = session.channels[frame.GetReset_().GetChannelId()]
		}
		session.mu.Unlock()
		if channel == nil {
			session.fail(fmt.Errorf("unexpected client frame"))
			return
		}
		switch {
		case frame.GetOpenAck() != nil:
			select {
			case channel.ack <- frame.GetOpenAck():
			default:
				session.fail(fmt.Errorf("duplicate channel acknowledgement"))
				return
			}
		case frame.GetData() != nil:
			channel.deliver(frame.GetData().GetData())
		case frame.GetHalfClose() != nil:
			channel.peerHalfClose()
		case frame.GetReset_() != nil:
			channel.fail(net.ErrClosed)
		}
	}
}

func (session *managedE2EBrokerSession) fail(err error) {
	session.mu.Lock()
	if session.err == nil {
		session.err = err
		close(session.done)
		for _, channel := range session.channels {
			channel.fail(err)
		}
	}
	session.mu.Unlock()
}

func (session *managedE2EBrokerSession) failure() error {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.err == nil {
		return net.ErrClosed
	}
	return session.err
}

type managedE2EBrokerChannel struct {
	session *managedE2EBrokerSession
	id      uint64
	ack     chan *externalproviderpb.OpenChannelAck
	notify  chan struct{}

	readMu   sync.Mutex
	writeMu  sync.Mutex
	mu       sync.Mutex
	chunks   [][]byte
	buffer   []byte
	peerEOF  bool
	writeEOF bool
	err      error
	closed   sync.Once
}

func newManagedE2EBrokerChannel(session *managedE2EBrokerSession, channelID uint64) *managedE2EBrokerChannel {
	return &managedE2EBrokerChannel{
		session: session, id: channelID,
		ack: make(chan *externalproviderpb.OpenChannelAck, 1), notify: make(chan struct{}, 1),
	}
}

func (connection *managedE2EBrokerChannel) signal() {
	select {
	case connection.notify <- struct{}{}:
	default:
	}
}

func (connection *managedE2EBrokerChannel) deliver(data []byte) {
	connection.mu.Lock()
	if connection.err == nil && !connection.peerEOF {
		connection.chunks = append(connection.chunks, append([]byte(nil), data...))
	}
	connection.mu.Unlock()
	connection.signal()
}

func (connection *managedE2EBrokerChannel) peerHalfClose() {
	connection.mu.Lock()
	connection.peerEOF = true
	connection.mu.Unlock()
	connection.signal()
}

func (connection *managedE2EBrokerChannel) fail(err error) {
	connection.mu.Lock()
	if connection.err == nil {
		connection.err = err
	}
	connection.mu.Unlock()
	connection.signal()
}

func (connection *managedE2EBrokerChannel) Read(destination []byte) (int, error) {
	if len(destination) == 0 {
		return 0, nil
	}
	connection.readMu.Lock()
	defer connection.readMu.Unlock()
	for {
		connection.mu.Lock()
		if len(connection.buffer) == 0 && len(connection.chunks) > 0 {
			connection.buffer = connection.chunks[0]
			connection.chunks = connection.chunks[1:]
		}
		if len(connection.buffer) > 0 {
			count := copy(destination, connection.buffer)
			connection.buffer = connection.buffer[count:]
			connection.mu.Unlock()
			return count, nil
		}
		if connection.err != nil {
			err := connection.err
			connection.mu.Unlock()
			return 0, err
		}
		if connection.peerEOF {
			connection.mu.Unlock()
			return 0, io.EOF
		}
		connection.mu.Unlock()
		select {
		case <-connection.notify:
		case <-connection.session.done:
			return 0, connection.session.failure()
		}
	}
}

func (connection *managedE2EBrokerChannel) Write(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	connection.writeMu.Lock()
	defer connection.writeMu.Unlock()
	connection.mu.Lock()
	if connection.writeEOF || connection.err != nil {
		err := connection.err
		if err == nil {
			err = net.ErrClosed
		}
		connection.mu.Unlock()
		return 0, err
	}
	connection.mu.Unlock()
	written := 0
	for written < len(data) {
		end := min(written+connection.session.maxData, len(data))
		if err := connection.session.send(&externalproviderpb.ServerFrame{
			SessionGeneration: connection.session.generation,
			Frame: &externalproviderpb.ServerFrame_Data{Data: &externalproviderpb.ChannelData{
				ChannelId: connection.id, Data: append([]byte(nil), data[written:end]...),
			}},
		}); err != nil {
			return written, err
		}
		written = end
	}
	return written, nil
}

func (connection *managedE2EBrokerChannel) CloseWrite() error {
	connection.writeMu.Lock()
	defer connection.writeMu.Unlock()
	connection.mu.Lock()
	if connection.writeEOF || connection.err != nil {
		connection.mu.Unlock()
		return net.ErrClosed
	}
	connection.writeEOF = true
	connection.mu.Unlock()
	return connection.session.send(&externalproviderpb.ServerFrame{
		SessionGeneration: connection.session.generation,
		Frame:             &externalproviderpb.ServerFrame_HalfClose{HalfClose: &externalproviderpb.HalfCloseChannel{ChannelId: connection.id}},
	})
}

func (connection *managedE2EBrokerChannel) Close() error {
	var closeErr error
	connection.closed.Do(func() {
		closeErr = connection.session.send(&externalproviderpb.ServerFrame{
			SessionGeneration: connection.session.generation,
			Frame: &externalproviderpb.ServerFrame_Reset_{Reset_: &externalproviderpb.ResetChannel{
				ChannelId: connection.id, GrpcCode: uint32(codes.Canceled), Reason: "test peer closed channel",
			}},
		})
		connection.fail(net.ErrClosed)
	})
	return closeErr
}

func (*managedE2EBrokerChannel) LocalAddr() net.Addr              { return managedE2EAddr("broker") }
func (*managedE2EBrokerChannel) RemoteAddr() net.Addr             { return managedE2EAddr("provider") }
func (*managedE2EBrokerChannel) SetDeadline(time.Time) error      { return nil }
func (*managedE2EBrokerChannel) SetReadDeadline(time.Time) error  { return nil }
func (*managedE2EBrokerChannel) SetWriteDeadline(time.Time) error { return nil }

type managedE2EAddr string

func (managedE2EAddr) Network() string        { return "external-provider-test" }
func (address managedE2EAddr) String() string { return string(address) }
