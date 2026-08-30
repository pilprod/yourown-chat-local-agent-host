//go:build darwin || linux

package managedprepare

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimepolicy"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
	"golang.org/x/sys/unix"
)

func TestPrepareCreatesAndRevalidatesExactOwnerDirectoriesIdempotently(t *testing.T) {
	base := canonicalTempDir(t)
	plan, policy := nativePreparePlanPolicy(t, base, 2)
	existingWorkspace := plan.Slots[0].WorkspaceDirectory
	if err := os.MkdirAll(filepath.Dir(existingWorkspace), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(existingWorkspace, 0o755); err != nil {
		t.Fatal(err)
	}
	providerRoot := policy.Capacities[0].ProviderHome
	existingProviderHome := filepath.Join(providerRoot, plan.Slots[0].ID)
	if err := os.MkdirAll(existingProviderHome, 0o700); err != nil {
		t.Fatal(err)
	}
	credentialPath := filepath.Join(existingProviderHome, "auth-state.json")
	credential := []byte("provider-owned-secret-that-prepare-must-not-read-or-copy")
	if err := os.WriteFile(credentialPath, credential, 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := Prepare(context.Background(), plan, policy)
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	bound, err := managedruntimepolicy.Bind(policy, plan)
	if err != nil {
		t.Fatal(err)
	}
	specs, err := directorySpecs(bound)
	if err != nil {
		t.Fatal(err)
	}
	if result.Capacities != 1 || result.Slots != 2 || result.Directories != len(specs) {
		t.Fatalf("Prepare() result = %#v, want one capacity, two slots, %d directories", result, len(specs))
	}
	for _, spec := range specs {
		info, err := os.Lstat(spec.path)
		if err != nil {
			t.Fatalf("Lstat(%s) error = %v", spec.label, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			t.Fatalf("%s was not prepared as a real directory: %v", spec.label, info.Mode())
		}
		if spec.kind == directoryPrivate && info.Mode().Perm() != 0o700 {
			t.Fatalf("%s mode = %04o, want 0700", spec.label, info.Mode().Perm())
		}
		if spec.kind == directoryWorkspace && (info.Mode().Perm()&0o700 != 0o700 || info.Mode().Perm()&0o022 != 0) {
			t.Fatalf("workspace mode = %04o, want owner rwx and no group/other write", info.Mode().Perm())
		}
	}

	gotCredential, err := os.ReadFile(credentialPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotCredential) != string(credential) {
		t.Fatal("managed prepare changed existing provider authentication state")
	}
	otherCredential := filepath.Join(providerRoot, plan.Slots[1].ID, filepath.Base(credentialPath))
	if _, err := os.Lstat(otherCredential); !os.IsNotExist(err) {
		t.Fatalf("managed prepare copied provider authentication state: %v", err)
	}

	second, err := Prepare(context.Background(), plan, policy)
	if err != nil {
		t.Fatalf("idempotent Prepare() error = %v", err)
	}
	if second != result {
		t.Fatalf("idempotent Prepare() result = %#v, want %#v", second, result)
	}
	assertMode(t, existingWorkspace, 0o755)
}

func TestPrepareIsSafeForConcurrentIdempotentCalls(t *testing.T) {
	base := canonicalTempDir(t)
	plan, policy := nativePreparePlanPolicy(t, base, 4)
	const callers = 8
	errors := make(chan error, callers)
	var wait sync.WaitGroup
	for range callers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, err := Prepare(context.Background(), plan, policy)
			errors <- err
		}()
	}
	wait.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatalf("concurrent Prepare() error = %v", err)
		}
	}
}

func TestPrepareUsesTheSameOwnerBoundLayoutForDockerCapacity(t *testing.T) {
	base := canonicalTempDir(t)
	config := managed.Config{
		Version: managed.ConfigVersionV3,
		Capacities: []managed.Capacity{{
			ID: "claude-docker", Runtime: materialize.ProviderClaude, Launcher: runner.ModeDocker,
			SlotProfileID: "claude-container", Slots: 1, Root: filepath.Join(base, "docker-capacity"),
		}},
	}
	plan, err := managed.BuildPlan(config)
	if err != nil {
		t.Fatal(err)
	}
	policy := managedruntimepolicy.Policy{
		Version: managedruntimepolicy.VersionV1,
		Capacities: []managedruntimepolicy.Capacity{{
			ID: "claude-docker", Launcher: runner.ModeDocker,
			Image:        "registry.example/client-local@sha256:" + strings.Repeat("b", 64),
			ProviderHome: filepath.Join(base, "provider-homes", "claude"), StopTimeoutSeconds: 30,
			Docker: &managedruntimepolicy.Docker{DockerExecutable: "/nonexistent/owner-selected/docker", Network: "bridge"},
		}},
	}

	result, err := Prepare(context.Background(), plan, policy)
	if err != nil {
		t.Fatalf("Prepare(docker capacity) error = %v", err)
	}
	if result.Capacities != 1 || result.Slots != 1 {
		t.Fatalf("Prepare(docker capacity) result = %#v", result)
	}
	for _, path := range []string{
		filepath.Join(plan.Slots[0].SlotDirectory, "home"),
		plan.Slots[0].WorkspaceDirectory,
		filepath.Join(policy.Capacities[0].ProviderHome, plan.Slots[0].ID),
	} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("prepared Docker path %q = info %v error %v", path, info, err)
		}
	}
}

func TestPrepareBindsOwnerPlanAndPolicyBeforeFilesystemMutation(t *testing.T) {
	base := canonicalTempDir(t)
	plan, policy := nativePreparePlanPolicy(t, base, 1)
	capacityRoot := filepath.Dir(filepath.Dir(plan.Slots[0].SlotDirectory))
	policy.Capacities[0].ID = "different-capacity"

	if _, err := Prepare(context.Background(), plan, policy); err == nil || !strings.Contains(err.Error(), "no runtime policy") {
		t.Fatalf("Prepare(mismatched policy) error = %v", err)
	}
	if _, err := os.Lstat(capacityRoot); !os.IsNotExist(err) {
		t.Fatalf("Prepare mutated the filesystem before authoritative binding: %v", err)
	}
}

func TestPrepareRejectsSymlinkWithoutWritingThroughIt(t *testing.T) {
	base := canonicalTempDir(t)
	plan, policy := nativePreparePlanPolicy(t, base, 1)
	capacityRoot := filepath.Dir(filepath.Dir(plan.Slots[0].SlotDirectory))
	outside := filepath.Join(base, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, capacityRoot); err != nil {
		t.Fatal(err)
	}

	if _, err := Prepare(context.Background(), plan, policy); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Prepare(symlink) error = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "slots")); !os.IsNotExist(err) {
		t.Fatalf("Prepare wrote through a capacity symlink: %v", err)
	}
	info, err := os.Lstat(capacityRoot)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Prepare replaced the unsafe symlink: info=%v error=%v", info, err)
	}
}

func TestPrepareRejectsUnsafeExistingPermissionsWithoutChangingThem(t *testing.T) {
	t.Run("private root", func(t *testing.T) {
		base := canonicalTempDir(t)
		plan, policy := nativePreparePlanPolicy(t, base, 1)
		capacityRoot := filepath.Dir(filepath.Dir(plan.Slots[0].SlotDirectory))
		if err := os.Mkdir(capacityRoot, 0o755); err != nil {
			t.Fatal(err)
		}

		if _, err := Prepare(context.Background(), plan, policy); err == nil || !strings.Contains(err.Error(), "mode 0700") {
			t.Fatalf("Prepare(0755 private root) error = %v", err)
		}
		assertMode(t, capacityRoot, 0o755)
		if _, err := os.Lstat(filepath.Join(capacityRoot, "slots")); !os.IsNotExist(err) {
			t.Fatalf("Prepare continued below an unsafe private root: %v", err)
		}
	})

	t.Run("writable workspace", func(t *testing.T) {
		base := canonicalTempDir(t)
		plan, policy := nativePreparePlanPolicy(t, base, 1)
		workspace := plan.Slots[0].WorkspaceDirectory
		if err := os.MkdirAll(workspace, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(workspace, 0o770); err != nil {
			t.Fatal(err)
		}

		if _, err := Prepare(context.Background(), plan, policy); err == nil || !strings.Contains(err.Error(), "must not be writable") {
			t.Fatalf("Prepare(group-writable workspace) error = %v", err)
		}
		assertMode(t, workspace, 0o770)
	})

	t.Run("regular file", func(t *testing.T) {
		base := canonicalTempDir(t)
		plan, policy := nativePreparePlanPolicy(t, base, 1)
		capacityRoot := filepath.Dir(filepath.Dir(plan.Slots[0].SlotDirectory))
		content := []byte("do-not-replace")
		if err := os.WriteFile(capacityRoot, content, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := Prepare(context.Background(), plan, policy); err == nil || !strings.Contains(err.Error(), "must be a directory") {
			t.Fatalf("Prepare(regular file) error = %v", err)
		}
		got, err := os.ReadFile(capacityRoot)
		if err != nil || string(got) != string(content) {
			t.Fatalf("Prepare replaced an unsafe existing entry: content=%q error=%v", got, err)
		}
		assertMode(t, capacityRoot, 0o600)
	})
}

func TestPrepareRejectsSymlinkInsertedBetweenMissingCheckAndMkdir(t *testing.T) {
	base := canonicalTempDir(t)
	plan, policy := nativePreparePlanPolicy(t, base, 1)
	target := plan.Slots[0].SlotDirectory
	outside := filepath.Join(base, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	injected := false
	hooks := filesystemHooks{beforeMkdir: func(path string) error {
		if path != target || injected {
			return nil
		}
		injected = true
		return os.Symlink(outside, target)
	}}

	if _, err := prepareWithHooks(context.Background(), plan, policy, hooks); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Prepare(mkdir race) error = %v", err)
	}
	if !injected {
		t.Fatal("mkdir race was not injected")
	}
	if _, err := os.Lstat(filepath.Join(outside, "home")); !os.IsNotExist(err) {
		t.Fatalf("Prepare wrote through race-inserted symlink: %v", err)
	}
	info, err := os.Lstat(target)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Prepare replaced race-inserted symlink: info=%v error=%v", info, err)
	}
}

func TestPrepareKeepsWritesOnOpenedDirectoryWhenPathIsSwapped(t *testing.T) {
	base := canonicalTempDir(t)
	plan, policy := nativePreparePlanPolicy(t, base, 1)
	capacityRoot := filepath.Dir(filepath.Dir(plan.Slots[0].SlotDirectory))
	slotsRoot := filepath.Join(capacityRoot, "slots")
	movedSlotsRoot := filepath.Join(capacityRoot, "slots-opened")
	outside := filepath.Join(base, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	opened := 0
	swapped := false
	hooks := filesystemHooks{afterDirectoryOpen: func(path string) error {
		if path != slotsRoot {
			return nil
		}
		opened++
		if opened != 2 {
			return nil
		}
		if err := os.Rename(slotsRoot, movedSlotsRoot); err != nil {
			return err
		}
		if err := os.Symlink(outside, slotsRoot); err != nil {
			return err
		}
		swapped = true
		return nil
	}}

	if _, err := prepareWithHooks(context.Background(), plan, policy, hooks); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Prepare(open-directory race) error = %v", err)
	}
	if !swapped {
		t.Fatal("opened-directory race was not injected")
	}
	if _, err := os.Lstat(filepath.Join(outside, plan.Slots[0].ID)); !os.IsNotExist(err) {
		t.Fatalf("Prepare escaped the opened directory descriptor: %v", err)
	}
	if info, err := os.Lstat(filepath.Join(movedSlotsRoot, plan.Slots[0].ID)); err != nil || !info.IsDir() {
		t.Fatalf("descriptor-relative creation did not stay in the opened directory: info=%v error=%v", info, err)
	}
}

func TestPrepareFinalIdentityCheckRejectsLateDirectorySwap(t *testing.T) {
	base := canonicalTempDir(t)
	plan, policy := nativePreparePlanPolicy(t, base, 1)
	target := filepath.Join(policy.Capacities[0].ProviderHome, plan.Slots[0].ID)
	moved := target + "-opened"
	outside := filepath.Join(base, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	hooks := filesystemHooks{beforeVerification: func() error {
		if err := os.Rename(target, moved); err != nil {
			return err
		}
		return os.Symlink(outside, target)
	}}

	if _, err := prepareWithHooks(context.Background(), plan, policy, hooks); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Prepare(late swap) error = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "auth-state.json")); !os.IsNotExist(err) {
		t.Fatalf("Prepare touched a late symlink target: %v", err)
	}
}

func TestPrepareFinalPermissionCheckRejectsLateModeChangeWithoutChmod(t *testing.T) {
	base := canonicalTempDir(t)
	plan, policy := nativePreparePlanPolicy(t, base, 1)
	target := filepath.Join(plan.Slots[0].SlotDirectory, "home")
	hooks := filesystemHooks{beforeVerification: func() error {
		return os.Chmod(target, 0o755)
	}}

	if _, err := prepareWithHooks(context.Background(), plan, policy, hooks); err == nil || !strings.Contains(err.Error(), "mode 0700") {
		t.Fatalf("Prepare(late mode change) error = %v", err)
	}
	assertMode(t, target, 0o755)
}

func TestDirectoryValidationRejectsForeignOwnership(t *testing.T) {
	preparer := unixDirectoryPreparer{uid: 501}
	foreign := directoryMetadata{mode: unix.S_IFDIR | 0o700, uid: 502}
	if err := preparer.validateTarget(foreign, directoryPrivate); err == nil || !strings.Contains(err.Error(), "current user") {
		t.Fatalf("validateTarget(foreign owner) error = %v", err)
	}
	if err := preparer.validateAncestor(foreign); err == nil || !strings.Contains(err.Error(), "current user or root") {
		t.Fatalf("validateAncestor(foreign owner) error = %v", err)
	}
}

func TestDistinctOwnerPathsCannotAliasOneDirectoryIdentity(t *testing.T) {
	identities := make(map[directoryIdentity]string)
	identity := directoryIdentity{device: 10, inode: 20}
	if err := recordDirectoryIdentity(identities, directorySpec{path: "/owner/one", label: "first"}, identity); err != nil {
		t.Fatal(err)
	}
	if err := recordDirectoryIdentity(identities, directorySpec{path: "/owner/two", label: "second"}, identity); err == nil ||
		!strings.Contains(err.Error(), "distinct owner paths") {
		t.Fatalf("recordDirectoryIdentity(alias) error = %v", err)
	}
}

func nativePreparePlanPolicy(t *testing.T, base string, slots int) (managed.Plan, managedruntimepolicy.Policy) {
	t.Helper()
	config := managed.Config{
		Version: managed.ConfigVersionV3,
		Capacities: []managed.Capacity{{
			ID: "codex-native", Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative,
			SlotProfileID: "codex-hardened", Slots: slots, Root: filepath.Join(base, "capacity"),
		}},
	}
	plan, err := managed.BuildPlan(config)
	if err != nil {
		t.Fatal(err)
	}
	policy := managedruntimepolicy.Policy{
		Version: managedruntimepolicy.VersionV1,
		Capacities: []managedruntimepolicy.Capacity{{
			ID: "codex-native", Launcher: runner.ModeNative,
			Image:        "registry.example/client-local@sha256:" + strings.Repeat("a", 64),
			ProviderHome: filepath.Join(base, "provider-homes", "codex"), StopTimeoutSeconds: 30,
			Native: &managedruntimepolicy.Native{
				RuntimeExecutable: "/opt/yourown-chat/client-local", ProviderExecutable: "/opt/codex/codex",
				FixedArgs: []string{"managed", "runtime", "serve"}, ReadinessPortBase: 18080,
			},
		}},
	}
	return plan, policy
}

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(resolved)
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("mode(%q) = %04o, want %04o", path, got, want)
	}
}
