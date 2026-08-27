package managedconnect

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/agent-substrate/substrate/pkg/proto/externalproviderpb"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/runner"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/substrateclient"
)

type testAuthorizer struct {
	registrationUID string
	grant           managed.SessionGrant
	err             error
	calls           int
}

func (authorizer *testAuthorizer) MintSessionForRegistration(context.Context) (string, managed.SessionGrant, error) {
	authorizer.calls++
	return authorizer.registrationUID, authorizer.grant, authorizer.err
}

func TestRunBindsExactRegistrationPolicyBeforeSession(t *testing.T) {
	policy := testSlotPolicy("codex-native", 2)
	grant, err := managed.NewSessionGrant([]byte("c2Vzc2lvbl9jcmVkZW50aWFs"), time.Now().Add(time.Minute), policy)
	if err != nil {
		t.Fatal(err)
	}
	authorizer := &testAuthorizer{registrationUID: "registration-01", grant: grant}
	plan := testPlan("codex-native", 2)
	factory := func(context.Context, uint64) (substrateclient.SessionBinding, error) {
		return substrateclient.SessionBinding{}, nil
	}
	called := false
	err = run(context.Background(), nil, authorizer, plan, factory, func(
		_ context.Context,
		_ externalproviderpb.ExternalProviderBrokerClient,
		registrationUID string,
		sessionGrant *managed.SessionGrant,
		advertisement managed.ConnectAdvertisement,
		gotFactory substrateclient.SessionBindingFactory,
	) error {
		called = true
		defer sessionGrant.Destroy()
		if registrationUID != "registration-01" || gotFactory == nil || advertisement.PolicyDigest != policy.Digest || len(advertisement.Slots) != 2 {
			t.Fatalf("session inputs = registration %q advertisement %#v", registrationUID, advertisement)
		}
		for index, slot := range advertisement.Slots {
			if slot.SlotID != plan.Slots[index].ID || slot.SlotProfileID != "codex-native" {
				t.Fatalf("advertised slot %d = %#v", index, slot)
			}
		}
		if _, ok := sessionGrant.Credential(); !ok {
			t.Fatal("session runner received a destroyed grant")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called || authorizer.calls != 1 {
		t.Fatalf("session called=%v authorization calls=%d", called, authorizer.calls)
	}
}

func TestRunDestroysGrantWhenPlanExceedsIssuedPolicy(t *testing.T) {
	grant, err := managed.NewSessionGrant(
		[]byte("c2Vzc2lvbl9jcmVkZW50aWFs"), time.Now().Add(time.Minute), testSlotPolicy("codex-native", 1),
	)
	if err != nil {
		t.Fatal(err)
	}
	authorizer := &testAuthorizer{registrationUID: "registration-01", grant: grant}
	runnerCalled := false
	err = run(context.Background(), nil, authorizer, testPlan("codex-native", 2), func(context.Context, uint64) (substrateclient.SessionBinding, error) {
		return substrateclient.SessionBinding{}, nil
	}, func(context.Context, externalproviderpb.ExternalProviderBrokerClient, string, *managed.SessionGrant, managed.ConnectAdvertisement, substrateclient.SessionBindingFactory) error {
		runnerCalled = true
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "registration grants at most") {
		t.Fatalf("Run() error = %v", err)
	}
	if runnerCalled {
		t.Fatal("session runner was called for an unauthorized plan")
	}
	if _, ok := authorizer.grant.Credential(); ok {
		t.Fatal("grant remained live after plan binding failure")
	}
}

func TestRunRejectsCanceledContextBeforeMint(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	authorizer := &testAuthorizer{}
	err := Run(ctx, nil, authorizer, managed.Plan{}, nil)
	if !errors.Is(err, context.Canceled) || authorizer.calls != 0 {
		t.Fatalf("Run() error=%v authorization calls=%d", err, authorizer.calls)
	}
}

func testSlotPolicy(profile string, maximum uint32) managed.SlotCapabilityPolicy {
	return managed.SlotCapabilityPolicy{
		Version: managed.SlotCapabilityPolicyVersionV1,
		Digest:  strings.Repeat("a", 64),
		Profiles: []managed.SlotCapabilityProfile{{
			ID: profile, MaxSlots: maximum,
		}},
	}
}

func testPlan(profile string, slots int) managed.Plan {
	plan := managed.Plan{Capacities: 1}
	for index := 0; index < slots; index++ {
		plan.Slots = append(plan.Slots, managed.Slot{
			ID: fmt.Sprintf("codex-%04d", index), CapacityID: "codex", Ordinal: index,
			Runtime: materialize.ProviderCodex, Launcher: runner.ModeNative, SlotProfileID: profile,
			SlotDirectory: "/owner/slots", WorkspaceDirectory: "/owner/workspaces",
		})
	}
	return plan
}
