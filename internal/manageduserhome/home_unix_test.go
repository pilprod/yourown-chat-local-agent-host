//go:build darwin || linux

package manageduserhome

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestResolveAcceptsVerifiedCurrentOSUserHome(t *testing.T) {
	home := resolvedPrivateDirectory(t)
	got, err := resolve(func() (*user.User, error) {
		return &user.User{Uid: strconv.Itoa(os.Geteuid()), HomeDir: home}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != home {
		t.Fatalf("verified home = %q, want %q", got, home)
	}
}

func TestResolveRejectsUnverifiedCurrentOSUserHome(t *testing.T) {
	t.Run("effective UID mismatch", func(t *testing.T) {
		home := resolvedPrivateDirectory(t)
		_, err := resolve(func() (*user.User, error) {
			return &user.User{Uid: strconv.Itoa(os.Geteuid() + 1), HomeDir: home}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "effective process user") {
			t.Fatalf("UID mismatch error = %v", err)
		}
	})

	t.Run("symbolic link", func(t *testing.T) {
		target := resolvedPrivateDirectory(t)
		link := filepath.Join(filepath.Dir(target), "managed-home-link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(link) })
		_, err := resolve(func() (*user.User, error) {
			return &user.User{Uid: strconv.Itoa(os.Geteuid()), HomeDir: link}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("symlink error = %v", err)
		}
	})

	t.Run("group writable", func(t *testing.T) {
		home := resolvedPrivateDirectory(t)
		if err := os.Chmod(home, 0o720); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
		_, err := resolve(func() (*user.User, error) {
			return &user.User{Uid: strconv.Itoa(os.Geteuid()), HomeDir: home}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "unsafe") {
			t.Fatalf("writable home error = %v", err)
		}
	})
}

func resolvedPrivateDirectory(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	return home
}
