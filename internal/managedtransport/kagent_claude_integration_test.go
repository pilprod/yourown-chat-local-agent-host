//go:build unix

package managedtransport

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedconfig"
)

// TestKagentClaudeExternalHostConformance is an opt-in cross-repository ABI
// check. It uses the real candidate kagent adapter with a metadata-only fake
// provider CLI, so it proves config translation, owner-path arguments,
// authentication preflight invocation, and transport-v2 readiness without
// reading or copying a user's Claude credential.
func TestKagentClaudeExternalHostConformance(t *testing.T) {
	kagentBinary := os.Getenv("KAGENT_CLAUDE_INTEGRATION_BIN")
	if kagentBinary == "" {
		t.Skip("set KAGENT_CLAUDE_INTEGRATION_BIN")
	}
	if !filepath.IsAbs(kagentBinary) || filepath.Clean(kagentBinary) != kagentBinary {
		t.Fatal("kagent Claude integration binary must be an absolute normalized path")
	}

	root := t.TempDir()
	dataDirectory := filepath.Join(root, "data")
	workspace := filepath.Join(root, "workspace")
	claudeHome := filepath.Join(root, "claude-home")
	for _, path := range []string{dataDirectory, workspace, claudeHome} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{
		filepath.Join(claudeHome, ".credentials.json"),
		filepath.Join(claudeHome, ".yourown-chat-managed-claude-home"),
	} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	claudeBinary := filepath.Join(root, "claude")
	if err := os.WriteFile(claudeBinary, []byte(`#!/bin/sh
case "$1" in
  --version) printf '%s\n' '2.1.236 (Claude Code)'; exit 0 ;;
  auth) test "$2" = status; exit $? ;;
  *) exit 64 ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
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

	configJSON := []byte(`{"version":"v2","runtime":"claude","root":{"templateName":"claude-conformance","instruction":"Stay scoped.","model":{"provider":"Anthropic","name":"claude-sonnet-4-6"}}}`)
	if err := managedconfig.ValidateKagentClaudePortableV2(configJSON); err != nil {
		t.Fatalf("host rejected compiler-shaped portable config: %v", err)
	}
	cardJSON, err := json.Marshal(map[string]any{"name": "claude-conformance"})
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(
		kagentBinary,
		"--mode=external-host",
		"--data-dir="+dataDirectory,
		"--workspace="+workspace,
		"--claude-home="+claudeHome,
		"--claude-bin="+claudeBinary,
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
			t.Fatalf("kagent Claude adapter exited before authenticated readiness: %s", integrationDiagnostic(stderr.String(), transportToken, readinessToken))
		}
		if !time.Now().Before(deadline) {
			stopIntegrationProcess(command)
			stopped = true
			t.Fatalf("timed out waiting for authenticated kagent Claude readiness: %s", integrationDiagnostic(stderr.String(), transportToken, readinessToken))
		}
		time.Sleep(50 * time.Millisecond)
	}
}
