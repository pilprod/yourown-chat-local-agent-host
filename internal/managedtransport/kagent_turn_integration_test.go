//go:build unix

package managedtransport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
)

func TestKagentCodexExternalHostTurnConformance(t *testing.T) {
	kagentBinary := os.Getenv("KAGENT_CODEX_INTEGRATION_BIN")
	if kagentBinary == "" {
		t.Skip("set KAGENT_CODEX_INTEGRATION_BIN")
	}
	requireAbsoluteIntegrationPath(t, "kagent Codex adapter", kagentBinary)

	root, dataDirectory, workspace, providerHome := prepareTurnIntegrationDirectories(t, "codex-home")
	for _, name := range []string{"auth.json", ".yourown-chat-managed-codex-home"} {
		if err := os.WriteFile(filepath.Join(providerHome, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	providerBinary := filepath.Join(root, "codex")
	writeTurnIntegrationExecutable(t, providerBinary, `#!/bin/sh
if [ "$1" = "--version" ]; then
  printf '%s\n' 'codex-cli 0.151.0'
  exit 0
fi
if [ "$1" != "app-server" ]; then
  exit 64
fi
trap 'exit 0' INT TERM
IFS= read -r initialize || exit 65
printf '{"id":1,"result":{"codexHome":"%s"}}\n' "$CODEX_HOME"
IFS= read -r initialized || exit 66
IFS= read -r operation || exit 67
case "$operation" in
  *'"method":"permissionProfile/list"'*)
    printf '%s\n' '{"id":2,"result":{"data":[{"id":"yourown_chat_local","allowed":true}],"nextCursor":null}}'
    IFS= read -r command || exit 68
    printf '%s\n' '{"id":3,"result":{"exitCode":43,"stdout":"","stderr":""}}'
    ;;
  *'"method":"thread/start"'*)
    printf '{"id":2,"result":{"thread":{"id":"11111111-1111-4111-8111-111111111111"},"runtimeWorkspaceRoots":["%s"],"activePermissionProfile":{"id":"yourown_chat_local"}}}\n' "$PWD"
    IFS= read -r turn || exit 69
    printf '%s\n' \
      '{"id":3,"result":{"turn":{"id":"22222222-2222-4222-8222-222222222222","status":"inProgress","items":[]}}}' \
      '{"method":"item/agentMessage/delta","params":{"threadId":"11111111-1111-4111-8111-111111111111","turnId":"22222222-2222-4222-8222-222222222222","itemId":"message-1","delta":"fake kagent codex turn"}}' \
      '{"method":"item/completed","params":{"threadId":"11111111-1111-4111-8111-111111111111","turnId":"22222222-2222-4222-8222-222222222222","completedAtMs":1,"item":{"type":"agentMessage","id":"message-1","text":"fake kagent codex turn"}}}' \
      '{"method":"turn/completed","params":{"threadId":"11111111-1111-4111-8111-111111111111","turn":{"id":"22222222-2222-4222-8222-222222222222","status":"completed","items":[]}}}'
    ;;
  *)
    exit 70
    ;;
esac
IFS= read -r unexpected || true
exit 0
`)

	configJSON := `{"version":"v2","runtime":"codex","root":{"templateName":"codex-turn-conformance","instruction":"Stay scoped.","model":{"provider":"OpenAI","name":"gpt-5.6-sol","reasoningEffort":"low"}}}`
	adapter := startTurnIntegrationAdapter(t, kagentBinary, []string{
		"--mode=external-host",
		"--data-dir=" + dataDirectory,
		"--workspace=" + workspace,
		"--codex-home=" + providerHome,
		"--codex-bin=" + providerBinary,
	}, configJSON, "codex-turn-conformance")
	waitForTurnIntegrationReadiness(t, adapter)
	assertTurnIntegrationResult(t, adapter.port, adapter.transportToken, "hermetic local turn", "fake kagent codex turn", 15*time.Second)
}

func TestKagentClaudeExternalHostTurnConformance(t *testing.T) {
	kagentBinary := os.Getenv("KAGENT_CLAUDE_INTEGRATION_BIN")
	if kagentBinary == "" {
		t.Skip("set KAGENT_CLAUDE_INTEGRATION_BIN")
	}
	requireAbsoluteIntegrationPath(t, "kagent Claude adapter", kagentBinary)

	root, dataDirectory, workspace, providerHome := prepareTurnIntegrationDirectories(t, "claude-home")
	for _, name := range []string{".credentials.json", ".yourown-chat-managed-claude-home"} {
		if err := os.WriteFile(filepath.Join(providerHome, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	providerBinary := filepath.Join(root, "claude")
	writeTurnIntegrationExecutable(t, providerBinary, `#!/bin/sh
if [ "$1" = "--version" ]; then
  printf '%s\n' '2.1.236 (Claude Code)'
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  exit 0
fi
cat >/dev/null
printf '%s\n' \
  '{"type":"system","subtype":"init","session_id":"33333333-3333-4333-8333-333333333333","cwd":"/scrubbed/workspace","tools":[]}' \
  '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"fake kagent claude turn"}}}' \
  '{"type":"result","subtype":"success","is_error":false,"result":"fake kagent claude turn","session_id":"33333333-3333-4333-8333-333333333333"}'
`)

	configJSON := `{"version":"v2","runtime":"claude","root":{"templateName":"claude-turn-conformance","instruction":"Stay scoped.","model":{"provider":"Anthropic","name":"claude-sonnet-4-6"}}}`
	adapter := startTurnIntegrationAdapter(t, kagentBinary, []string{
		"--mode=external-host",
		"--data-dir=" + dataDirectory,
		"--workspace=" + workspace,
		"--claude-home=" + providerHome,
		"--claude-bin=" + providerBinary,
	}, configJSON, "claude-turn-conformance")
	waitForTurnIntegrationReadiness(t, adapter)
	assertTurnIntegrationResult(t, adapter.port, adapter.transportToken, "hermetic local turn", "fake kagent claude turn", 15*time.Second)
}

// TestKagentClaudeExternalHostLiveTurn is an explicit owner-run smoke test for
// the complete managed external-host path. It is skipped by default because it
// requires a separately authenticated, slot-owned Claude home and consumes a
// real subscription turn. The test never enumerates or opens that home.
func TestKagentClaudeExternalHostLiveTurn(t *testing.T) {
	kagentBinary := os.Getenv("KAGENT_CLAUDE_LIVE_ADAPTER_BIN")
	providerBinary := os.Getenv("KAGENT_CLAUDE_LIVE_PROVIDER_BIN")
	providerHome := os.Getenv("KAGENT_CLAUDE_LIVE_PROVIDER_HOME")
	if kagentBinary == "" && providerBinary == "" && providerHome == "" {
		t.Skip("set KAGENT_CLAUDE_LIVE_ADAPTER_BIN, KAGENT_CLAUDE_LIVE_PROVIDER_BIN, and KAGENT_CLAUDE_LIVE_PROVIDER_HOME")
	}
	if kagentBinary == "" || providerBinary == "" || providerHome == "" {
		t.Fatal("all live Claude integration paths must be set together")
	}
	requireAbsoluteIntegrationPath(t, "kagent Claude adapter", kagentBinary)
	requireAbsoluteIntegrationPath(t, "Claude provider", providerBinary)
	requireAbsoluteIntegrationPath(t, "Claude provider home", providerHome)

	root := t.TempDir()
	dataDirectory := filepath.Join(root, "data")
	workspace := filepath.Join(root, "workspace")
	for _, path := range []string{dataDirectory, workspace} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	configJSON := `{"version":"v2","runtime":"claude","root":{"templateName":"claude-live-turn","instruction":"Follow the request exactly and do not use tools.","model":{"provider":"Anthropic","name":"claude-sonnet-4-6"}}}`
	adapter := startTurnIntegrationAdapter(t, kagentBinary, []string{
		"--mode=external-host",
		"--data-dir=" + dataDirectory,
		"--workspace=" + workspace,
		"--claude-home=" + providerHome,
		"--claude-bin=" + providerBinary,
	}, configJSON, "claude-live-turn")
	waitForTurnIntegrationReadiness(t, adapter)
	assertTurnIntegrationResult(
		t,
		adapter.port,
		adapter.transportToken,
		"Reply exactly KAGENT_MANAGED_CLAUDE_OK. Do not call tools or modify files.",
		"KAGENT_MANAGED_CLAUDE_OK",
		2*time.Minute,
	)
	entries, err := os.ReadDir(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("live Claude turn changed the isolated workspace: %d entries", len(entries))
	}
}

func prepareTurnIntegrationDirectories(t *testing.T, providerHomeName string) (root, dataDirectory, workspace, providerHome string) {
	t.Helper()
	root = t.TempDir()
	dataDirectory = filepath.Join(root, "data")
	workspace = filepath.Join(root, "workspace")
	providerHome = filepath.Join(root, providerHomeName)
	for _, path := range []string{dataDirectory, workspace, providerHome} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return root, dataDirectory, workspace, providerHome
}

func writeTurnIntegrationExecutable(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
		t.Fatal(err)
	}
}

func requireAbsoluteIntegrationPath(t *testing.T, name, path string) {
	t.Helper()
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		t.Fatalf("%s integration binary must be an absolute normalized path", name)
	}
}

type turnIntegrationAdapter struct {
	command        *exec.Cmd
	port           int
	transportToken string
	readinessToken string
	stderr         *bytes.Buffer
	done           chan struct{}
}

func startTurnIntegrationAdapter(
	t *testing.T,
	kagentBinary string,
	arguments []string,
	configJSON string,
	cardName string,
) *turnIntegrationAdapter {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	transportToken := randomIntegrationToken(t)
	readinessToken := randomIntegrationToken(t)
	for readinessToken == transportToken {
		readinessToken = randomIntegrationToken(t)
	}
	cardJSON, err := json.Marshal(map[string]any{"name": cardName})
	if err != nil {
		t.Fatal(err)
	}
	arguments = append(append([]string(nil), arguments...), "--port="+strconv.Itoa(port))
	command := exec.Command(kagentBinary, arguments...)
	command.Env = integrationEnvironment(os.Environ(), map[string]string{
		"KAGENT_CONFIG_JSON":           configJSON,
		"KAGENT_AGENT_CARD_JSON":       string(cardJSON),
		"YOUROWN_CHAT_TRANSPORT_TOKEN": transportToken,
		"YOUROWN_CHAT_READINESS_TOKEN": readinessToken,
	})
	command.Stdout = io.Discard
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	adapter := &turnIntegrationAdapter{
		command: command, port: port, transportToken: transportToken,
		readinessToken: readinessToken, stderr: &stderr, done: make(chan struct{}),
	}
	go func() {
		_ = command.Wait()
		close(adapter.done)
	}()
	t.Cleanup(func() { stopTurnIntegrationAdapter(adapter) })
	return adapter
}

func stopTurnIntegrationAdapter(adapter *turnIntegrationAdapter) {
	if adapter == nil || adapter.command == nil || adapter.command.Process == nil {
		return
	}
	select {
	case <-adapter.done:
		return
	default:
	}
	_ = adapter.command.Process.Signal(os.Interrupt)
	select {
	case <-adapter.done:
		return
	case <-time.After(2 * time.Second):
		_ = adapter.command.Process.Signal(syscall.SIGKILL)
		<-adapter.done
	}
}

func waitForTurnIntegrationReadiness(t *testing.T, adapter *turnIntegrationAdapter) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if err := integrationReadiness(adapter.port, adapter.transportToken, adapter.readinessToken); err == nil {
			return
		}
		select {
		case <-adapter.done:
			t.Fatalf("kagent adapter exited before authenticated readiness: %s", integrationDiagnostic(adapter.stderr.String(), adapter.transportToken, adapter.readinessToken))
		default:
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("timed out waiting for authenticated kagent readiness: %s", integrationDiagnostic(adapter.stderr.String(), adapter.transportToken, adapter.readinessToken))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func assertTurnIntegrationResult(t *testing.T, port int, transportToken, prompt, expectedText string, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(timeout)); err != nil {
		t.Fatal(err)
	}
	if err := AuthenticateV2(ctx, connection, transportToken); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "turn-conformance",
		"method":  "SendMessage",
		"params": map[string]any{"message": map[string]any{
			"messageId": "44444444-4444-4444-8444-444444444444",
			"taskId":    "55555555-5555-4555-8555-555555555555",
			"contextId": "66666666-6666-4666-8666-666666666666",
			"role":      "ROLE_USER",
			"parts":     []any{map[string]any{"text": prompt}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	if err := request.Write(connection); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(connection), request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("kagent A2A status = %s", response.Status)
	}
	const maximumResponseBytes = 1 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, maximumResponseBytes+1))
	if err != nil {
		t.Fatal(err)
	}
	if len(body) > maximumResponseBytes {
		t.Fatal("kagent A2A response exceeded 1 MiB")
	}
	var envelope struct {
		Error  json.RawMessage `json:"error"`
		Result struct {
			Task *a2atype.Task `json:"task"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode kagent A2A response: %v", err)
	}
	if len(envelope.Error) != 0 && string(envelope.Error) != "null" {
		t.Fatalf("kagent A2A response error: %s", envelope.Error)
	}
	if envelope.Result.Task == nil || envelope.Result.Task.Status.State != a2atype.TaskStateCompleted {
		t.Fatalf("kagent A2A task did not complete: %s", body)
	}
	var text strings.Builder
	for _, artifact := range envelope.Result.Task.Artifacts {
		for _, part := range artifact.Parts {
			text.WriteString(part.Text())
		}
	}
	if text.String() != expectedText {
		t.Fatalf("kagent A2A artifact text = %q, want %q", text.String(), expectedText)
	}
}
