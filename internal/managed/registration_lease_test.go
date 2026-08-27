package managed

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
}

func TestRegistrationLeaseRejectsSymlinkOrUnsafeRoot(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "registration")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	rootLink := filepath.Join(parent, "registration-link")
	if err := os.Symlink(root, rootLink); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireRegistrationLease(rootLink); err == nil {
		t.Fatal("registration lease accepted a symbolic-link root")
	}
	if _, err := AcquireRegistrationLease("relative/root"); err == nil {
		t.Fatal("registration lease accepted a relative root")
	}
}

func TestLeasedStoreRejectsReplacementRootIdentity(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("registration advisory lock is not implemented on this platform")
	}
	parent := t.TempDir()
	root := filepath.Join(parent, "registration")
	store, lease, err := OpenIsolatedLeasedRegistrationStore(root, filepath.Join(parent, "runtime"))
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	renamed := filepath.Join(parent, "registration-old")
	if err := os.Rename(root, renamed); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); err == nil || errors.Is(err, ErrRegistrationNotFound) {
		t.Fatalf("leased store accepted a replacement root: %v", err)
	}
	replacement, err := AcquireRegistrationLease(root)
	if err != nil {
		t.Fatalf("independent replacement root should have independent identity: %v", err)
	}
	if err := replacement.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireRegistrationLease(renamed); !errors.Is(err, ErrRegistrationBusy) {
		t.Fatalf("renamed leased inode error = %v, want ErrRegistrationBusy", err)
	}
}

func TestOpenIsolatedLeasedRegistrationStoreUsesSameResolvedRoot(t *testing.T) {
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
	store, lease, err := OpenIsolatedLeasedRegistrationStore(filepath.Join(linkedParent, "registration"), filepath.Join(parent, "runtime"))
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

func TestRegistrationRootIsolationRejectsRawAndResolvedOverlap(t *testing.T) {
	parent := t.TempDir()
	protected := filepath.Join(parent, "managed")
	if err := ValidateRegistrationRootIsolation(filepath.Join(parent, "registration")); err == nil {
		t.Fatal("registration isolation accepted an empty runtime boundary set")
	}
	for _, test := range []struct {
		name string
		root string
	}{
		{name: "equal", root: protected},
		{name: "registration contains runtime", root: parent},
		{name: "runtime contains registration", root: filepath.Join(protected, "registration")},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateRegistrationRootIsolation(test.root, protected); err == nil {
				t.Fatal("overlapping registration root was accepted")
			}
		})
	}

	realParent := filepath.Join(parent, "real")
	if err := os.Mkdir(realParent, 0o700); err != nil {
		t.Fatal(err)
	}
	linkedParent := filepath.Join(parent, "linked")
	if err := os.Symlink(realParent, linkedParent); err != nil {
		t.Fatal(err)
	}
	aliasedRoot := filepath.Join(linkedParent, "registration")
	lease, err := AcquireRegistrationLease(aliasedRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if err := lease.ValidateIsolation(realParent); err == nil {
		t.Fatal("resolved registration root alias was accepted inside a protected root")
	}
}

func TestRegistrationLeaseReleaseReportsClosedAuthorityDescriptor(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("registration advisory lock is not implemented on this platform")
	}
	lease, err := AcquireRegistrationLease(filepath.Join(t.TempDir(), "registration"))
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(); err == nil || !strings.Contains(err.Error(), "unlock managed registration root") {
		t.Fatalf("Release() error = %v", err)
	}
}

func TestOpenIsolatedLeasedStoreRejectsAliasesBeforeStoreCleanup(t *testing.T) {
	parent := t.TempDir()
	protected := filepath.Join(parent, "protected")
	registration := filepath.Join(protected, "registration")
	if err := os.MkdirAll(registration, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(registration, registrationTempPrefix+"sentinel"+registrationTempSuffix)
	if err := os.WriteFile(sentinel, []byte("must remain"), 0o600); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(parent, "linked-protected")
	if err := os.Symlink(protected, linked); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenIsolatedLeasedRegistrationStore(filepath.Join(linked, "registration"), protected); err == nil {
		t.Fatal("registration alias inside protected root was accepted")
	}
	if raw, err := os.ReadFile(sentinel); err != nil || string(raw) != "must remain" {
		t.Fatalf("rejected alias reached store cleanup: %q, %v", raw, err)
	}

	runtimeReal := filepath.Join(parent, "runtime-real")
	if err := os.Mkdir(runtimeReal, 0o700); err != nil {
		t.Fatal(err)
	}
	runtimeAlias := filepath.Join(parent, "runtime-alias")
	if err := os.Symlink(runtimeReal, runtimeAlias); err != nil {
		t.Fatal(err)
	}
	unsafeRoot := filepath.Join(runtimeReal, "registration")
	if _, _, err := OpenIsolatedLeasedRegistrationStore(unsafeRoot, runtimeAlias); err == nil {
		t.Fatal("runtime-root alias around registration root was accepted")
	}
	if _, err := os.Lstat(unsafeRoot); !os.IsNotExist(err) {
		t.Fatalf("unsafe root was created before alias rejection: %v", err)
	}
}
