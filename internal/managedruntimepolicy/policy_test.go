package managedruntimepolicy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
)

const (
	testNativeImage = "us-docker.pkg.dev/yourown-chat/agents/client-local@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testDockerImage = "us-docker.pkg.dev/yourown-chat/agents/client-local@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type policyDocument struct {
	Version    string             `json:"version"`
	Capacities []capacityDocument `json:"capacities"`
}

type capacityDocument struct {
	ID                 string          `json:"id"`
	Launcher           string          `json:"launcher"`
	RuntimeContract    string          `json:"runtimeContract,omitempty"`
	Image              string          `json:"image"`
	ProviderHome       string          `json:"providerHome"`
	StopTimeoutSeconds uint32          `json:"stopTimeoutSeconds"`
	Native             *nativeDocument `json:"native,omitempty"`
	Docker             *dockerDocument `json:"docker,omitempty"`
}

func TestDecodeAndBindKagentCodexOwnerContract(t *testing.T) {
	document := testDocument(t)
	// Remove the unrelated Docker capacity so the test plan remains native-only.
	document.Capacities = document.Capacities[1:]
	document.Capacities[0].RuntimeContract = string(managedruntimecontract.KagentCodexV1)
	document.Capacities[0].Native.RuntimeExecutable = "/opt/kagent/kagent-codex"
	document.Capacities[0].Native.FixedArgs = []string{}
	document.Capacities[0].Native.HostFilesystemAccess = HostFilesystemAccessRead
	policy := decodeDocument(t, document)
	plan := buildPlan(t, filepath.Join(t.TempDir(), "managed"), 1)
	plan.Capacities = 1
	plan.Slots = plan.Slots[1:]
	plan.Slots[0].ID = "codex-0000"
	plan.Slots[0].Ordinal = 0

	bound, err := Bind(policy, plan)
	if err != nil {
		t.Fatalf("Bind() error = %v", err)
	}
	if len(bound.Slots) != 1 || bound.Slots[0].RuntimeContract != managedruntimecontract.KagentCodexV1 ||
		bound.Slots[0].Native.RuntimeExecutable != "/opt/kagent/kagent-codex" || len(bound.Slots[0].Native.FixedArgs) != 0 {
		t.Fatalf("kagent Codex owner contract = %#v", bound.Slots)
	}

	plan.Slots[0].Runtime = materialize.ProviderClaude
	if _, err := Bind(policy, plan); err == nil || !strings.Contains(err.Error(), "non-Codex") {
		t.Fatalf("Bind(non-Codex) error = %v", err)
	}
}

type nativeDocument struct {
	RuntimeExecutable    string   `json:"runtimeExecutable"`
	ProviderExecutable   string   `json:"providerExecutable"`
	FixedArgs            []string `json:"fixedArgs"`
	ReadinessPortBase    uint16   `json:"readinessPortBase"`
	HostFilesystemAccess string   `json:"hostFilesystemAccess,omitempty"`
}

type dockerDocument struct {
	DockerExecutable string `json:"dockerExecutable"`
	Network          string `json:"network"`
}

func TestDecodeAcceptsStrictOrderNeutralV1Policy(t *testing.T) {
	document := testDocument(t)
	raw := marshalDocument(t, document)
	policy, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	if policy.Version != VersionV1 || len(policy.Capacities) != 2 {
		t.Fatalf("decoded policy metadata = %v", policy)
	}
	if policy.Capacities[0].Docker == nil || policy.Capacities[1].Native == nil {
		t.Fatalf("decoded launcher variants = %v", policy)
	}

	// Object member order is not authority. The same exact fields in a
	// different order must decode to the same policy.
	reordered := fmt.Sprintf(`{"capacities":%s,"version":"v1"}`, rawField(t, raw, "capacities"))
	second, err := Decode([]byte(reordered))
	if err != nil {
		t.Fatalf("Decode(reordered) error = %v", err)
	}
	if !reflect.DeepEqual(policy, second) {
		t.Fatalf("order-neutral policies differ: first=%v second=%v", policy, second)
	}
}

func TestDecodeRejectsUnknownDuplicateAndWrongVariantFields(t *testing.T) {
	base := string(marshalDocument(t, testDocument(t)))
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "duplicate top", raw: strings.Replace(base, `"version":"v1"`, `"version":"v1","version":"v1"`, 1), want: "duplicate JSON object key"},
		{name: "duplicate capacity", raw: strings.Replace(base, `"id":"claude"`, `"id":"claude","id":"claude"`, 1), want: "duplicate JSON object key"},
		{name: "duplicate variant", raw: strings.Replace(base, `"network":"bridge"`, `"network":"bridge","network":"bridge"`, 1), want: "duplicate JSON object key"},
		{name: "unknown top", raw: strings.Replace(base, `"capacities":`, `"credential":"secret","capacities":`, 1), want: "exactly the documented fields"},
		{name: "unknown capacity", raw: strings.Replace(base, `"id":"claude"`, `"token":"secret","id":"claude"`, 1), want: "exactly the documented fields"},
		{name: "unknown native", raw: strings.Replace(base, `"runtimeExecutable":"/opt/yourown-chat/client-local"`, `"env":{"OPENAI_API_KEY":"secret"},"runtimeExecutable":"/opt/yourown-chat/client-local"`, 1), want: "exactly the documented fields"},
		{name: "both variants", raw: strings.Replace(base, `"docker":{"dockerExecutable"`, `"native":{},"docker":{"dockerExecutable"`, 1), want: "exactly the documented fields"},
		{name: "wrong variant", raw: strings.Replace(base, `"docker":{"dockerExecutable"`, `"native":{"dockerExecutable"`, 1), want: "field \"docker\" is required"},
		{name: "wrong version", raw: strings.Replace(base, `"version":"v1"`, `"version":"v2"`, 1), want: `version must be "v1"`},
		{name: "multiple documents", raw: base + `{}`, want: "multiple JSON values"},
		{name: "unpaired surrogate", raw: strings.Replace(base, `"id":"claude"`, `"id":"\ud800"`, 1), want: "high surrogate"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Decode([]byte(test.raw))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Decode() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestDecodeRejectsInvalidOwnerAuthority(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*policyDocument)
		want   string
	}{
		{name: "empty", mutate: func(document *policyDocument) { document.Capacities = []capacityDocument{} }, want: "between 1 and"},
		{name: "unsorted", mutate: func(document *policyDocument) { slices.Reverse(document.Capacities) }, want: "sorted unique IDs"},
		{name: "duplicate", mutate: func(document *policyDocument) { document.Capacities[1].ID = document.Capacities[0].ID }, want: "sorted unique IDs"},
		{name: "tag only image", mutate: func(document *policyDocument) { document.Capacities[0].Image = "example/client-local:latest" }, want: "digest-pinned"},
		{name: "image option", mutate: func(document *policyDocument) {
			document.Capacities[0].Image = "--privileged@sha256:" + strings.Repeat("a", 64)
		}, want: "digest-pinned"},
		{name: "relative provider home", mutate: func(document *policyDocument) { document.Capacities[0].ProviderHome = "auth/claude" }, want: "absolute normalized non-root"},
		{name: "provider home root", mutate: func(document *policyDocument) { document.Capacities[0].ProviderHome = string(filepath.Separator) }, want: "absolute normalized non-root"},
		{name: "overlapping provider homes", mutate: func(document *policyDocument) {
			document.Capacities[1].ProviderHome = filepath.Join(document.Capacities[0].ProviderHome, "codex")
		}, want: "providerHome roots must be non-overlapping"},
		{name: "zero stop timeout", mutate: func(document *policyDocument) { document.Capacities[0].StopTimeoutSeconds = 0 }, want: "stopTimeoutSeconds"},
		{name: "long stop timeout", mutate: func(document *policyDocument) { document.Capacities[0].StopTimeoutSeconds = 301 }, want: "stopTimeoutSeconds"},
		{name: "unknown runtime contract", mutate: func(document *policyDocument) { document.Capacities[1].RuntimeContract = "cluster-selected" }, want: "contract"},
		{name: "kagent fixed argv", mutate: func(document *policyDocument) {
			document.Capacities[1].RuntimeContract = string(managedruntimecontract.KagentCodexV1)
		}, want: "fixedArgs must be empty"},
		{name: "relative runtime executable", mutate: func(document *policyDocument) { document.Capacities[1].Native.RuntimeExecutable = "client-local" }, want: "runtimeExecutable"},
		{name: "relative provider executable", mutate: func(document *policyDocument) { document.Capacities[1].Native.ProviderExecutable = "codex" }, want: "providerExecutable"},
		{name: "null fixed args", mutate: func(document *policyDocument) { document.Capacities[1].Native.FixedArgs = nil }, want: "fixedArgs must be an array"},
		{name: "nul fixed arg", mutate: func(document *policyDocument) {
			document.Capacities[1].Native.FixedArgs = []string{"managed\x00runtime"}
		}, want: "invalid argument"},
		{name: "privileged port", mutate: func(document *policyDocument) { document.Capacities[1].Native.ReadinessPortBase = 1023 }, want: "readinessPortBase"},
		{name: "relative docker executable", mutate: func(document *policyDocument) { document.Capacities[0].Docker.DockerExecutable = "docker" }, want: "dockerExecutable"},
		{name: "host network", mutate: func(document *policyDocument) { document.Capacities[0].Docker.Network = "host" }, want: `docker.network must be "bridge"`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			document := testDocument(t)
			test.mutate(&document)
			_, err := Decode(marshalDocument(t, document))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Decode() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestBindExpandsOwnerPolicyWithoutTouchingPrivatePaths(t *testing.T) {
	base := t.TempDir()
	managedRoot := filepath.Join(base, "managed-not-created")
	providerRoot := filepath.Join(base, "provider-homes-not-created")
	plan := buildPlan(t, managedRoot, 2)
	policy := decodeDocument(t, testDocumentAt(providerRoot))

	bound, err := Bind(policy, plan)
	if err != nil {
		t.Fatalf("Bind() error = %v", err)
	}
	if len(bound.Slots) != 3 {
		t.Fatalf("bound slots = %d, want 3", len(bound.Slots))
	}
	container := bound.Slots[0]
	if container.ID != "claude-0000" || container.Launcher != runner.ModeDocker || container.Docker == nil || container.Native != nil {
		t.Fatalf("bound Docker slot = %v", container)
	}
	if container.Image != testDockerImage || !reflect.DeepEqual(container.Docker.AllowedImages, []string{testDockerImage}) {
		t.Fatalf("Docker image authority was not preserved")
	}
	if container.Docker.DockerExecutable != "/usr/local/bin/docker" || container.Docker.Network != "bridge" {
		t.Fatalf("bound Docker owner policy = %v", container.Docker)
	}

	for ordinal, slot := range bound.Slots[1:] {
		if slot.ID != fmt.Sprintf("codex-%04d", ordinal) || slot.Native == nil || slot.Docker != nil {
			t.Fatalf("bound native slot[%d] = %v", ordinal, slot)
		}
		wantListen := fmt.Sprintf("127.0.0.1:%d", 18080+ordinal)
		wantReady := fmt.Sprintf("http://%s/readyz", wantListen)
		if slot.Native.ListenAddress != wantListen || slot.Native.ReadinessURL != wantReady {
			t.Fatalf("slot[%d] readiness = %q / %q", ordinal, slot.Native.ListenAddress, slot.Native.ReadinessURL)
		}
		if slot.Native.RuntimeExecutable != "/opt/yourown-chat/client-local" || slot.Native.ProviderExecutable != "/opt/codex/codex" || !reflect.DeepEqual(slot.Native.FixedArgs, []string{"managed", "runtime", "serve"}) {
			t.Fatalf("slot[%d] executable authority changed", ordinal)
		}
		if slot.ProviderHome != filepath.Join(providerRoot, "codex", slot.ID) {
			t.Fatalf("slot[%d] provider home = %q", ordinal, slot.ProviderHome)
		}
		if slot.StopTimeout != 45*time.Second || slot.SlotDirectory != plan.Slots[ordinal+1].SlotDirectory || slot.WorkspaceDirectory != plan.Slots[ordinal+1].WorkspaceDirectory {
			t.Fatalf("slot[%d] local projection is incomplete", ordinal)
		}
	}
	if _, err := os.Stat(managedRoot); !os.IsNotExist(err) {
		t.Fatalf("Bind touched managed root: %v", err)
	}
	if _, err := os.Stat(providerRoot); !os.IsNotExist(err) {
		t.Fatalf("Bind touched provider home root: %v", err)
	}

	// Returned slices do not alias the validated policy.
	bound.Slots[1].Native.FixedArgs[0] = "tampered"
	bound.Slots[0].Docker.AllowedImages[0] = "tampered"
	second, err := Bind(policy, plan)
	if err != nil {
		t.Fatalf("Bind(second) error = %v", err)
	}
	if second.Slots[1].Native.FixedArgs[0] != "managed" || second.Slots[0].Docker.AllowedImages[0] != testDockerImage {
		t.Fatalf("bound result aliases prior mutable output")
	}
}

func TestBindKeepsLauncherImageAndExecutablesOutsidePlanAuthority(t *testing.T) {
	base := t.TempDir()
	plan := buildPlan(t, filepath.Join(base, "managed"), 1)
	policy := decodeDocument(t, testDocumentAt(filepath.Join(base, "auth")))

	for _, forbidden := range []string{"Image", "Executable", "Arguments", "ProviderHome"} {
		if _, exists := reflect.TypeOf(managed.Slot{}).FieldByName(forbidden); exists {
			t.Fatalf("managed plan unexpectedly carries cluster-selectable field %q", forbidden)
		}
	}
	bound, err := Bind(policy, plan)
	if err != nil {
		t.Fatalf("Bind() error = %v", err)
	}
	if bound.Slots[0].Image != policy.Capacities[0].Image || bound.Slots[1].Image != policy.Capacities[1].Image || bound.Slots[1].Native.RuntimeExecutable != policy.Capacities[1].Native.RuntimeExecutable {
		t.Fatalf("Bind did not preserve exact owner authority")
	}

	plan.Slots[1].Launcher = runner.ModeDocker
	if _, err := Bind(policy, plan); err == nil || !strings.Contains(err.Error(), "does not match owner runtime policy") {
		t.Fatalf("Bind(mutated launcher) error = %v", err)
	}
}

func TestBindRejectsMissingExtraMalformedAndOverlappingPlan(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "managed")
	providerRoot := filepath.Join(base, "auth")
	policy := decodeDocument(t, testDocumentAt(providerRoot))
	basePlan := buildPlan(t, root, 1)

	tests := []struct {
		name   string
		policy Policy
		mutate func(*managed.Plan)
		want   string
	}{
		{name: "missing policy", policy: Policy{Version: VersionV1, Capacities: slices.Clone(policy.Capacities[1:])}, want: "has no runtime policy"},
		{name: "extra policy", policy: policy, mutate: func(plan *managed.Plan) { plan.Slots = plan.Slots[1:]; plan.Capacities = 1 }, want: "exactly the same capacities"},
		{name: "count mismatch", policy: policy, mutate: func(plan *managed.Plan) { plan.Capacities++ }, want: "exactly the same capacities"},
		{name: "ordinal gap", policy: policy, mutate: func(plan *managed.Plan) { plan.Slots[1].Ordinal = 1; plan.Slots[1].ID = "codex-0001" }, want: "contiguous from zero"},
		{name: "path injection", policy: policy, mutate: func(plan *managed.Plan) { plan.Slots[0].WorkspaceDirectory = filepath.Join(base, "cluster-selected") }, want: "paths do not match"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan := clonePlan(basePlan)
			if test.mutate != nil {
				test.mutate(&plan)
			}
			_, err := Bind(test.policy, plan)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Bind() error = %v, want containing %q", err, test.want)
			}
		})
	}

	overlapDocument := testDocumentAt(providerRoot)
	overlapDocument.Capacities[0].ProviderHome = root
	overlapPolicy := decodeDocument(t, overlapDocument)
	if _, err := Bind(overlapPolicy, basePlan); err == nil || !strings.Contains(err.Error(), "must not overlap") {
		t.Fatalf("Bind(overlapping provider/capacity roots) error = %v", err)
	}

	for _, test := range []struct {
		name   string
		mutate func(*policyDocument)
	}{
		{name: "native runtime executable in another workspace", mutate: func(document *policyDocument) {
			document.Capacities[1].Native.RuntimeExecutable = filepath.Join(basePlan.Slots[0].WorkspaceDirectory, "client-local")
		}},
		{name: "provider executable in another slot", mutate: func(document *policyDocument) {
			document.Capacities[1].Native.ProviderExecutable = filepath.Join(basePlan.Slots[0].SlotDirectory, "codex")
		}},
		{name: "docker executable in another provider home", mutate: func(document *policyDocument) {
			document.Capacities[0].Docker.DockerExecutable = filepath.Join(providerRoot, "codex", "docker")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			document := testDocumentAt(providerRoot)
			test.mutate(&document)
			policy := decodeDocument(t, document)
			if _, err := Bind(policy, basePlan); err == nil || !strings.Contains(err.Error(), "outside every agent-writable") {
				t.Fatalf("Bind(agent-writable executable) error = %v", err)
			}
		})
	}
}

func TestBindValidatesScaledReadinessPortRangeAndUniqueness(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "managed")
	providerRoot := filepath.Join(base, "auth")

	document := testDocumentAt(providerRoot)
	document.Capacities = document.Capacities[1:]
	document.Capacities[0].Native.ReadinessPortBase = 65535
	policy := decodeDocument(t, document)
	config := managed.Config{
		Version: managed.ConfigVersionV3,
		Capacities: []managed.Capacity{{
			ID: "codex", Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative,
			SlotProfileID: "codex-native", Slots: 2, Root: root,
		}},
	}
	plan, err := managed.BuildPlan(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Bind(policy, plan); err == nil || !strings.Contains(err.Error(), "exceed 65535") {
		t.Fatalf("Bind(port overflow) error = %v", err)
	}

	uniqueDocument := testDocumentAt(providerRoot)
	uniqueDocument.Capacities = []capacityDocument{
		uniqueDocument.Capacities[1],
		{
			ID: "zulu", Launcher: "native", Image: testNativeImage,
			ProviderHome: filepath.Join(providerRoot, "zulu"), StopTimeoutSeconds: 30,
			Native: &nativeDocument{RuntimeExecutable: "/opt/yourown-chat/client-local", ProviderExecutable: "/opt/claude/claude", FixedArgs: []string{}, ReadinessPortBase: 18080},
		},
	}
	uniquePolicy := decodeDocument(t, uniqueDocument)
	uniqueConfig := managed.Config{Version: managed.ConfigVersionV3, Capacities: []managed.Capacity{
		{ID: "codex", Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative, SlotProfileID: "codex-native", Slots: 1, Root: root},
		{ID: "zulu", Runtime: materialize.ProviderClaude, Launcher: runner.ModeNative, SlotProfileID: "claude-native", Slots: 1, Root: root},
	}}
	uniquePlan, err := managed.BuildPlan(uniqueConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Bind(uniquePolicy, uniquePlan); err == nil || !strings.Contains(err.Error(), "same readiness port") {
		t.Fatalf("Bind(port collision) error = %v", err)
	}
}

func TestLoadRequiresStableOwnerOnlyFileWithoutMaterializingPolicyPaths(t *testing.T) {
	directory := t.TempDir()
	providerRoot := filepath.Join(directory, "provider-not-created")
	raw := marshalDocument(t, testDocumentAt(providerRoot))
	policyPath := filepath.Join(directory, "runtime-policy.json")
	if err := os.WriteFile(policyPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(policyPath); err != nil {
		t.Fatalf("Load(owner-only) error = %v", err)
	}
	if _, err := os.Stat(providerRoot); !os.IsNotExist(err) {
		t.Fatalf("Load materialized provider root: %v", err)
	}

	if err := os.Chmod(policyPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(policyPath); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Fatalf("Load(world-readable) error = %v", err)
	}
	if err := os.Chmod(policyPath, 0o600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(directory, "runtime-policy-link.json")
	if err := os.Symlink(policyPath, symlink); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(symlink); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Load(symlink) error = %v", err)
	}
	if _, err := Load(filepath.Join("relative", "runtime-policy.json")); err == nil || !strings.Contains(err.Error(), "absolute and normalized") {
		t.Fatalf("Load(relative) error = %v", err)
	}

	insecureParent := filepath.Join(directory, "insecure")
	if err := os.Mkdir(insecureParent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(insecureParent, 0o777); err != nil {
		t.Fatal(err)
	}
	insecurePath := filepath.Join(insecureParent, "runtime-policy.json")
	if err := os.WriteFile(insecurePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(insecurePath); err == nil || !strings.Contains(err.Error(), "parent must not be writable") {
		t.Fatalf("Load(insecure parent) error = %v", err)
	}
}

func TestPolicyAndBoundProjectionAreRedactedAndNotJSONSerializable(t *testing.T) {
	base := t.TempDir()
	policy := decodeDocument(t, testDocumentAt(filepath.Join(base, "secret-provider-home")))
	bound, err := Bind(policy, buildPlan(t, filepath.Join(base, "managed"), 1))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{policy, policy.Capacities[1], *policy.Capacities[1].Native, bound, bound.Slots[1], *bound.Slots[1].Native} {
		formatted := fmt.Sprintf("%v %+v %#v", value, value, value)
		for _, secret := range []string{"secret-provider-home", "/opt/codex/codex", testNativeImage, "runtime serve"} {
			if strings.Contains(formatted, secret) {
				t.Fatalf("formatted value leaked %q: %q", secret, formatted)
			}
		}
		if _, err := json.Marshal(value); err == nil || !strings.Contains(err.Error(), "serialization is disabled") {
			t.Fatalf("json.Marshal(%T) error = %v", value, err)
		}
	}
}

func testDocument(t *testing.T) policyDocument {
	t.Helper()
	return testDocumentAt(filepath.Join(t.TempDir(), "provider-homes"))
}

func testDocumentAt(providerRoot string) policyDocument {
	return policyDocument{
		Version: VersionV1,
		Capacities: []capacityDocument{
			{
				ID: "claude", Launcher: "docker", Image: testDockerImage,
				ProviderHome: filepath.Join(providerRoot, "claude"), StopTimeoutSeconds: 30,
				Docker: &dockerDocument{DockerExecutable: "/usr/local/bin/docker", Network: "bridge"},
			},
			{
				ID: "codex", Launcher: "native", Image: testNativeImage,
				ProviderHome: filepath.Join(providerRoot, "codex"), StopTimeoutSeconds: 45,
				Native: &nativeDocument{
					RuntimeExecutable: "/opt/yourown-chat/client-local", ProviderExecutable: "/opt/codex/codex",
					FixedArgs: []string{"managed", "runtime", "serve"}, ReadinessPortBase: 18080,
				},
			},
		},
	}
}

func marshalDocument(t *testing.T, document policyDocument) []byte {
	t.Helper()
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func decodeDocument(t *testing.T, document policyDocument) Policy {
	t.Helper()
	policy, err := Decode(marshalDocument(t, document))
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

func rawField(t *testing.T, raw []byte, field string) string {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	return string(object[field])
}

func buildPlan(t *testing.T, root string, nativeSlots int) managed.Plan {
	t.Helper()
	config := managed.Config{
		Version: managed.ConfigVersionV3,
		Capacities: []managed.Capacity{
			{ID: "claude", Runtime: materialize.ProviderClaude, Launcher: runner.ModeDocker, SlotProfileID: "claude-docker", Slots: 1, Root: root},
			{ID: "codex", Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative, SlotProfileID: "codex-native", Slots: nativeSlots, Root: root},
		},
	}
	plan, err := managed.BuildPlan(config)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func clonePlan(plan managed.Plan) managed.Plan {
	return managed.Plan{Capacities: plan.Capacities, Slots: slices.Clone(plan.Slots)}
}
