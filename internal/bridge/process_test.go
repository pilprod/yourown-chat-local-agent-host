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
