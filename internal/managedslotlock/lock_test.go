//go:build darwin || linux

package managedslotlock

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestAcquireSerializesExactPreparedSlot(t *testing.T) {
	slotID, slot := preparedSlotForTest(t)
	first, err := Acquire(slotID, slot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(slotID, slot); !errors.Is(err, ErrBusy) {
		t.Fatalf("second slot owner error = %v", err)
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	third, err := Acquire(slotID, slot)
	if err != nil {
		t.Fatalf("slot lock after release = %v", err)
	}
	if err := third.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestQuarantinePersistsAcrossLockRelease(t *testing.T) {
	slotID, slot := preparedSlotForTest(t)
	lock, err := Acquire(slotID, slot)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Quarantine(); err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if next, err := Acquire(slotID, slot); !errors.Is(err, ErrQuarantined) {
		if next != nil {
			_ = next.Release()
		}
		t.Fatalf("slot after quarantine = %v, want ErrQuarantined", err)
	}
	info, err := os.Stat(filepath.Join(slot, filename))
	if err != nil || info.Size() == 0 || info.Mode().Perm() != 0o600 {
		t.Fatalf("durable quarantine lock file = %v, %v", info, err)
	}
}

func TestAcquireRejectsSymlinkAndHardLinkedLockFiles(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(*testing.T, string, string)
	}{
		{name: "symlink", setup: func(t *testing.T, slot, lockPath string) {
			target := filepath.Join(filepath.Dir(slot), "lock-target")
			if err := os.WriteFile(target, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, lockPath); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "dangling symlink", setup: func(t *testing.T, slot, lockPath string) {
			target := filepath.Join(filepath.Dir(slot), "must-not-be-created")
			if err := os.Symlink(target, lockPath); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("lock acquisition followed dangling symlink: %v", err)
				}
			})
		}},
		{name: "hard link", setup: func(t *testing.T, slot, lockPath string) {
			if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(lockPath, filepath.Join(slot, "lock-alias")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "fifo", setup: func(t *testing.T, _ string, lockPath string) {
			if err := syscall.Mkfifo(lockPath, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			slotID, slot := preparedSlotForTest(t)
			lockPath := filepath.Join(slot, filename)
			test.setup(t, slot, lockPath)
			if lock, err := Acquire(slotID, slot); err == nil {
				_ = lock.Release()
				t.Fatal("unsafe lock file acquired lifecycle ownership")
			}
		})
	}
}

func preparedSlotForTest(t *testing.T) (string, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	slotID := "codex-native-0000"
	slot := filepath.Join(base, slotID)
	if err := os.Mkdir(slot, 0o700); err != nil {
		t.Fatal(err)
	}
	return slotID, slot
}
