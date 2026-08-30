//go:build darwin || linux

package managedruntime

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

func TestStopNativeProcessWaitsForDaemonizedDescendantGroup(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "descendant-started")
	target := filepath.Join(root, "provider-home")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	const script = `(
		trap '' TERM HUP
		: > "$1"
		while :; do
			chmod 0755 "$2"
			sleep 0.01
		done
	) >/dev/null 2>&1 &
	exit 0`
	process, err := runner.NewOSExecutor().Start(context.Background(), runner.Command{
		Path:        "/bin/sh",
		Arguments:   []string{"-c", script, "managed-runtime-test", marker, target},
		Directory:   root,
		Environment: os.Environ(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = process.Kill()
		if waiter, ok := process.(runner.ProcessGroupWaiter); ok {
			_ = waiter.WaitForProcessGroupExit(2 * time.Second)
		}
	})

	select {
	case <-process.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("daemonizing direct child did not exit")
	}
	waitForNativeProcessTest(t, 2*time.Second, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, "daemonized descendant did not start")
	if err := os.Chmod(target, 0o700); err != nil {
		t.Fatal(err)
	}
	waitForNativeProcessTest(t, 2*time.Second, func() bool {
		info, err := os.Stat(target)
		return err == nil && info.Mode().Perm() == 0o755
	}, "daemonized descendant did not mutate its reachable directory")

	if err := stopNativeProcess(t.Context(), process, 250*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o700); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("provider-home mode after process-group cleanup = %04o, want 0700", got)
	}
}

func waitForNativeProcessTest(t *testing.T, timeout time.Duration, condition func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(message)
}
