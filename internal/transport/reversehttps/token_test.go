package reversehttps

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFileTokenSourceRequiresOwnerOnlyRegularFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "connector.token")
	token := strings.Repeat("a", minTokenBytes)
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	source, err := NewFileTokenSource(path)
	if err != nil {
		t.Fatalf("NewFileTokenSource() error = %v", err)
	}
	got, err := source.Token(context.Background())
	if err != nil {
		t.Fatalf("Token() error = %v", err)
	}
	if got != token {
		t.Fatal("Token() did not return the file token")
	}

	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Token(context.Background()); err == nil {
		t.Fatal("Token() accepted a group-readable file")
	}
}

func TestFileTokenSourceRejectsSymlinksAndUnsafeContents(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target.token")
	if err := os.WriteFile(target, []byte(strings.Repeat("b", minTokenBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "link.token")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileTokenSource(link); err == nil {
		t.Fatal("NewFileTokenSource() accepted a symbolic link")
	}

	unsafe := filepath.Join(directory, "unsafe.token")
	if err := os.WriteFile(unsafe, []byte(strings.Repeat("c", minTokenBytes)+" secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileTokenSource(unsafe); err == nil {
		t.Fatal("NewFileTokenSource() accepted whitespace in a token")
	}
}

func TestInjectedTokenSourceErrorsAreSanitized(t *testing.T) {
	connector := newTestConnector(t, RuntimeCodex, 1, httpClientFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("HTTP client must not be called")
		return nil, nil
	}), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), TokenSourceFunc(func(context.Context) (string, error) {
		return "", errors.New("secret-token-value")
	}))

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := connector.Start(ctx)
	if err == nil {
		t.Fatal("Start() succeeded without an authentication token")
	}
	if strings.Contains(err.Error(), "secret-token-value") {
		t.Fatal("Start() exposed a TokenSource error")
	}
}
