package managed

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestRegistrationLeaseSerializesProcessesAndReleases(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("registration advisory lock is not implemented on this platform")
	}
	root := filepath.Join(t.TempDir(), "registration")
	first, err := AcquireRegistrationLease(root)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	if _, err := AcquireRegistrationLease(root); !errors.Is(err, ErrRegistrationBusy) {
		t.Fatalf("second lease error = %v, want ErrRegistrationBusy", err)
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("idempotent release error = %v", err)
	}
	second, err := AcquireRegistrationLease(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Release(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(root, registrationLockFileName))
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("registration lock info = %v, %v", info, err)
	}
}

func TestRegistrationLeaseRejectsSymlinkOrUnsafeRoot(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "registration")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, registrationLockFileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireRegistrationLease(root); err == nil {
		t.Fatal("registration lease accepted a symbolic-link lock")
	}
	if _, err := AcquireRegistrationLease("relative/root"); err == nil {
		t.Fatal("registration lease accepted a relative root")
	}
}

func TestOpenLeasedRegistrationStoreUsesSameResolvedRoot(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("registration advisory lock is not implemented on this platform")
	}
	parent := t.TempDir()
	realParent := filepath.Join(parent, "real")
	if err := os.Mkdir(realParent, 0o700); err != nil {
		t.Fatal(err)
	}
	linkedParent := filepath.Join(parent, "linked")
	if err := os.Symlink(realParent, linkedParent); err != nil {
		t.Fatal(err)
	}
	store, lease, err := OpenLeasedRegistrationStore(filepath.Join(linkedParent, "registration"))
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	want, err := filepath.EvalSymlinks(filepath.Join(realParent, "registration"))
	if err != nil {
		t.Fatal(err)
	}
	if store.root != want || lease.root != want {
		t.Fatalf("resolved roots = store %q lease %q, want %q", store.root, lease.root, want)
	}
	if _, err := AcquireRegistrationLease(want); !errors.Is(err, ErrRegistrationBusy) {
		t.Fatalf("resolved root second lease error = %v", err)
	}
}
