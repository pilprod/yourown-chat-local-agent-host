package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunProcessDoesNotExposeClientOutputInError(t *testing.T) {
	directory := t.TempDir()
	script := filepath.Join(directory, "failing-client")
	const secret = "sensitive-client-diagnostic"
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho '"+secret+"' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := runProcess(context.Background(), script, nil, directory, "")
	if err == nil {
		t.Fatal("expected process error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("process output leaked through error: %v", err)
	}
}

func TestReadFileLimitedRejectsLargeResponse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "response")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 17)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readFileLimited(path, 16); err == nil {
		t.Fatal("expected oversized response to be rejected")
	}
}

func TestRunProcessWithUnsetEnvRemovesOnlySelectedVariables(t *testing.T) {
	directory := t.TempDir()
	script := filepath.Join(directory, "inspect-environment")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s|%s' \"${REMOVE_FROM_CHILD-unset}\" \"${KEEP_IN_CHILD-unset}\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REMOVE_FROM_CHILD", "remove-me")
	t.Setenv("KEEP_IN_CHILD", "keep-me")
	result, err := runProcessWithUnsetEnv(context.Background(), script, nil, directory, "", []string{"REMOVE_FROM_CHILD"})
	if err != nil {
		t.Fatalf("runProcessWithUnsetEnv error = %v", err)
	}
	if got, want := string(result.Stdout), "unset|keep-me"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestRunProcessPreservesEnvironmentByDefault(t *testing.T) {
	directory := t.TempDir()
	script := filepath.Join(directory, "inspect-environment")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s' \"${PRESERVE_IN_CHILD-unset}\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRESERVE_IN_CHILD", "present")
	result, err := runProcess(context.Background(), script, nil, directory, "")
	if err != nil {
		t.Fatalf("runProcess error = %v", err)
	}
	if got, want := string(result.Stdout), "present"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestRunProcessNeverExposesAgentHostSecrets(t *testing.T) {
	directory := t.TempDir()
	script := filepath.Join(directory, "inspect-environment")
	source := "#!/bin/sh\n" +
		"if [ -n \"${AGENT_HOST_BEARER_TOKEN+x}\" ] || [ -n \"${AGENT_HOST_BEARER_TOKEN_FILE+x}\" ] || " +
		"[ -n \"${AGENT_HOST_CONNECTOR_TOKEN+x}\" ] || [ -n \"${AGENT_HOST_CONNECTOR_TOKEN_FILE+x}\" ] || " +
		"[ -n \"${BRIDGE_BEARER_TOKEN+x}\" ] || [ -n \"${BRIDGE_BEARER_TOKEN_FILE+x}\" ]; then exit 9; fi\n" +
		"printf clean\n"
	if err := os.WriteFile(script, []byte(source), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range hostSecretEnvironment {
		t.Setenv(name, "must-not-reach-provider")
	}
	result, err := runProcess(context.Background(), script, nil, directory, "")
	if err != nil {
		t.Fatalf("runProcess error = %v", err)
	}
	if got := string(result.Stdout); got != "clean" {
		t.Fatalf("stdout = %q", got)
	}
}
