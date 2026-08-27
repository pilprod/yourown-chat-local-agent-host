package managed

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadEnrollmentCredential(t *testing.T) {
	root := t.TempDir()
	credentialBytes := []byte("ISEhISEhISEhISEhISEhISEhISEhISEhISEhISEhISE")
	path := filepath.Join(root, "enrollment-token")
	if err := os.WriteFile(path, append(append([]byte(nil), credentialBytes...), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	credential, err := LoadEnrollmentCredential(path)
	if err != nil {
		t.Fatalf("LoadEnrollmentCredential() error = %v", err)
	}
	defer credential.Destroy()
	got, ok := credential.Bytes()
	if !ok {
		t.Fatal("credential is unavailable")
	}
	defer zeroSecret(got)
	if !bytes.Equal(got, credentialBytes) {
		t.Fatal("loaded credential differs from the file value")
	}
	fileValue, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read source after load: %v", err)
	}
	defer zeroSecret(fileValue)
	if !bytes.Equal(fileValue, append(append([]byte(nil), credentialBytes...), '\n')) {
		t.Fatal("LoadEnrollmentCredential mutated its source file")
	}

	credential.Destroy()
	if destroyed, available := credential.Bytes(); available || destroyed != nil {
		zeroSecret(destroyed)
		t.Fatal("Destroy did not clear the enrollment credential")
	}
}

func TestLoadEnrollmentCredentialAcceptsExactAndCRLF(t *testing.T) {
	credentialBytes := []byte("IiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiI")
	for _, suffix := range []string{"", "\r\n"} {
		t.Run(strings.ReplaceAll(suffix, "\r", "cr"), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(path, append(append([]byte(nil), credentialBytes...), suffix...), 0o600); err != nil {
				t.Fatal(err)
			}
			credential, err := LoadEnrollmentCredential(path)
			if err != nil {
				t.Fatalf("LoadEnrollmentCredential() error = %v", err)
			}
			credential.Destroy()
		})
	}
}

func TestLoadEnrollmentCredentialRejectsUnsafeInput(t *testing.T) {
	valid := "IyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyM"
	tests := []struct {
		name    string
		payload string
		mode    os.FileMode
	}{
		{name: "empty", payload: "", mode: 0o600},
		{name: "only newline", payload: "\n", mode: 0o600},
		{name: "multiple lines", payload: valid + "\n" + valid, mode: 0o600},
		{name: "multiple newlines", payload: valid + "\n\n", mode: 0o600},
		{name: "space", payload: valid + " ", mode: 0o600},
		{name: "padded", payload: valid + "=", mode: 0o600},
		{name: "group readable", payload: valid, mode: 0o640},
		{name: "world readable", payload: valid, mode: 0o604},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(path, []byte(test.payload), test.mode); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadEnrollmentCredential(path); err == nil {
				t.Fatal("LoadEnrollmentCredential() succeeded")
			}
		})
	}

	if _, err := LoadEnrollmentCredential("relative-token"); err == nil {
		t.Fatal("relative path succeeded")
	}
	if _, err := LoadEnrollmentCredential(filepath.Clean(string(filepath.Separator))); err == nil {
		t.Fatal("directory path succeeded")
	}
}

func TestLoadEnrollmentCredentialRejectsSymlinkAndUnsafeParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission and symlink semantics differ on Windows")
	}
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.WriteFile(target, []byte("JCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQ"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEnrollmentCredential(link); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("symlink error = %v", err)
	}

	unsafeParent := filepath.Join(root, "unsafe")
	if err := os.Mkdir(unsafeParent, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unsafeParent, 0o777); err != nil {
		t.Fatal(err)
	}
	unsafeToken := filepath.Join(unsafeParent, "token")
	if err := os.WriteFile(unsafeToken, []byte("JSUlJSUlJSUlJSUlJSUlJSUlJSUlJSUlJSUlJSUlJSU"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEnrollmentCredential(unsafeToken); err == nil {
		t.Fatal("credential below unsafe parent succeeded")
	}
}

func TestEnrollmentCredentialErrorsNeverContainCredential(t *testing.T) {
	secret := "secret-with-invalid-symbol!"
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadEnrollmentCredential(path)
	if err == nil {
		t.Fatal("LoadEnrollmentCredential() succeeded")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("error contains credential plaintext")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected not-exist error")
	}
}
