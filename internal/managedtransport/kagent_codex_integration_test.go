//go:build unix

package managedtransport

import (
	"bufio"
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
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

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedconfig"
)

// TestKagentCodexExternalHostConformance is an opt-in cross-repository release
// check. It runs the real kagent adapter against an owner-pinned Codex binary,
// waits for adapter.New's credential-isolation proof, then authenticates the
// private readiness connection with this host's protocol-v2 implementation.
func TestKagentCodexExternalHostConformance(t *testing.T) {
	kagentBinary := os.Getenv("KAGENT_CODEX_INTEGRATION_BIN")
	codexBinary := os.Getenv("CODEX_INTEGRATION_BIN")
	if kagentBinary == "" || codexBinary == "" {
		t.Skip("set KAGENT_CODEX_INTEGRATION_BIN and CODEX_INTEGRATION_BIN")
	}
	for name, path := range map[string]string{"kagent adapter": kagentBinary, "Codex": codexBinary} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			t.Fatalf("%s integration binary must be an absolute normalized path", name)
		}
	}

	root := t.TempDir()
	dataDirectory := filepath.Join(root, "data")
	workspace := filepath.Join(root, "workspace")
	codexHome := filepath.Join(root, "codex-home")
	for _, path := range []string{dataDirectory, workspace, codexHome} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{
		filepath.Join(codexHome, "auth.json"),
		filepath.Join(codexHome, ".yourown-chat-managed-codex-home"),
	} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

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

	// This is the exact compiler-shaped canonical portable v2 document. The
	// host validates it unchanged; the external adapter translates it to its
	// private numeric runtime config after owner paths/argv have been selected.
	configJSON := []byte(`{"version":"v2","runtime":"codex","root":{"templateName":"codex-conformance","instruction":"Stay scoped.","model":{"provider":"OpenAI","name":"gpt-5.6-sol","reasoningEffort":"ultra","serviceTier":"fast"}}}`)
	if err := managedconfig.ValidateKagentCodexPortableV2(configJSON); err != nil {
		t.Fatalf("host rejected compiler-shaped portable config: %v", err)
	}
	cardJSON, err := json.Marshal(map[string]any{"name": "codex-conformance"})
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(
		kagentBinary,
		"--mode=external-host",
		"--data-dir="+dataDirectory,
		"--workspace="+workspace,
		"--codex-home="+codexHome,
		"--codex-bin="+codexBinary,
		"--port="+strconv.Itoa(port),
	)
	command.Env = integrationEnvironment(os.Environ(), map[string]string{
		"KAGENT_CONFIG_JSON":           string(configJSON),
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
	stopped := false
	defer func() {
		if !stopped {
			stopIntegrationProcess(command)
		}
	}()

	deadline := time.Now().Add(20 * time.Second)
	for {
		if err := integrationReadiness(port, transportToken, readinessToken); err == nil {
			break
		}
		if err := command.Process.Signal(syscall.Signal(0)); err != nil {
			stopIntegrationProcess(command)
			stopped = true
			t.Fatalf("kagent Codex adapter exited before authenticated readiness: %s", integrationDiagnostic(stderr.String(), transportToken, readinessToken))
		}
		if !time.Now().Before(deadline) {
			stopIntegrationProcess(command)
			stopped = true
			t.Fatalf("timed out waiting for authenticated kagent Codex readiness: %s", integrationDiagnostic(stderr.String(), transportToken, readinessToken))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func integrationDiagnostic(value string, secrets ...string) string {
	for _, secret := range secrets {
		value = strings.ReplaceAll(value, secret, "[redacted]")
	}
	value = strings.TrimSpace(value)
	if len(value) > 4<<10 {
		value = value[len(value)-(4<<10):]
	}
	if value == "" {
		return "no child diagnostic"
	}
	return value
}

func TestExistingKagentCodexTransportConformance(t *testing.T) {
	rawPort := os.Getenv("KAGENT_CODEX_INTEGRATION_PORT")
	transportToken := os.Getenv("KAGENT_CODEX_INTEGRATION_TRANSPORT_TOKEN")
	readinessToken := os.Getenv("KAGENT_CODEX_INTEGRATION_READINESS_TOKEN")
	if rawPort == "" || transportToken == "" || readinessToken == "" {
		t.Skip("set existing kagent Codex port and integration tokens")
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil {
		t.Fatal(err)
	}
	if err := integrationReadiness(port, transportToken, readinessToken); err != nil {
		t.Fatal(err)
	}
}

func integrationReadiness(port int, transportToken, readinessToken string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	dialer := net.Dialer{}
	connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return err
	}
	defer connection.Close()
	if err := AuthenticateV2(ctx, connection, transportToken); err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/readyz", nil)
	if err != nil {
		return err
	}
	if err := request.Write(connection); err != nil {
		return err
	}
	response, err := http.ReadResponse(bufio.NewReader(connection), request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("X-YourOwn-Chat-Readiness-Token") != readinessToken {
		return errors.New("kagent Codex readiness identity mismatch")
	}
	return nil
}

func integrationEnvironment(current []string, values map[string]string) []string {
	blocked := map[string]struct{}{
		"KAGENT_CONFIG_JSON": {}, "KAGENT_AGENT_CARD_JSON": {},
		"YOUROWN_CHAT_TRANSPORT_TOKEN": {}, "YOUROWN_CHAT_READINESS_TOKEN": {},
		"OPENAI_API_KEY": {}, "CODEX_API_KEY": {}, "CODEX_ACCESS_TOKEN": {},
		"CODEX_HOME": {}, "CODEX_BIN": {},
		"ANTHROPIC_API_KEY": {}, "ANTHROPIC_AUTH_TOKEN": {}, "ANTHROPIC_BASE_URL": {},
		"CLAUDE_CODE_OAUTH_TOKEN": {}, "CLAUDE_CONFIG_DIR": {}, "CLAUDE_BIN": {},
	}
	result := make([]string, 0, len(current)+len(values))
	for _, item := range current {
		name, _, found := strings.Cut(item, "=")
		if _, skip := blocked[name]; found && skip {
			continue
		}
		result = append(result, item)
	}
	for name, value := range values {
		result = append(result, name+"="+value)
	}
	return result
}

func randomIntegrationToken(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := cryptorand.Read(raw); err != nil {
		t.Fatal(err)
	}
	defer zeroBytes(raw)
	return hex.EncodeToString(raw)
}

func stopIntegrationProcess(command *exec.Cmd) {
	if command == nil || command.Process == nil {
		return
	}
	_ = command.Process.Signal(os.Interrupt)
	done := make(chan struct{})
	go func() {
		_ = command.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-time.After(2 * time.Second):
		_ = command.Process.Signal(syscall.SIGKILL)
		<-done
	}
}
