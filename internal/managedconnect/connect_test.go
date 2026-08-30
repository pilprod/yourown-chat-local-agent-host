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
	factory := func(context.Context, uint64, substrateclient.ActorEgressDialer) (substrateclient.SessionBinding, error) {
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
	err = run(context.Background(), nil, authorizer, testPlan("codex-native", 2), func(context.Context, uint64, substrateclient.ActorEgressDialer) (substrateclient.SessionBinding, error) {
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

type rotatingAuthorizer struct {
	policy      managed.SlotCapabilityPolicy
	credentials []string
	calls       int
}

func (authorizer *rotatingAuthorizer) MintSessionForRegistration(context.Context) (string, managed.SessionGrant, error) {
	if authorizer.calls >= len(authorizer.credentials) {
		return "", managed.SessionGrant{}, fmt.Errorf("unexpected session mint")
	}
	credential := authorizer.credentials[authorizer.calls]
	authorizer.calls++
	grant, err := managed.NewSessionGrant([]byte(credential), time.Now().Add(time.Minute), authorizer.policy)
	return "registration-01", grant, err
}

func TestSuperviseFailsClosedAfterReadyWithoutRunReplay(t *testing.T) {
	policy := testSlotPolicy("codex-native", 1)
	authorizer := &rotatingAuthorizer{
		policy:      policy,
		credentials: []string{"c2Vzc2lvbi0x", "c2Vzc2lvbi0y"},
	}
	var generations []uint64
	shutdownCalled := false
	factory := func(_ context.Context, generation uint64, _ substrateclient.ActorEgressDialer) (substrateclient.SessionBinding, error) {
		generations = append(generations, generation)
		return substrateclient.SessionBinding{Shutdown: func(context.Context) error {
			shutdownCalled = true
			return nil
		}}, nil
	}
	runs := 0
	waited := false
	err := supervise(context.Background(), nil, authorizer, testPlan("codex-native", 1), factory, supervisorDependencies{
		runSession: func(
			attemptContext context.Context,
			_ externalproviderpb.ExternalProviderBrokerClient,
			_ string,
			grant *managed.SessionGrant,
			_ managed.ConnectAdvertisement,
			attemptFactory substrateclient.SessionBindingFactory,
		) error {
			runs++
			grant.Destroy()
			binding, factoryErr := attemptFactory(attemptContext, 101, nil)
			if factoryErr != nil {
				return factoryErr
			}
			if binding.Shutdown == nil {
				t.Fatal("factory returned no generation cleanup")
			}
			if cleanupErr := binding.Shutdown(context.Background()); cleanupErr != nil {
				return cleanupErr
			}
			return fmt.Errorf("sanitized transport loss: %w", substrateclient.ErrSessionTransient)
		},
		wait: func(_ context.Context, _ time.Duration) error {
			waited = true
			return nil
		},
		jitter: func(delay time.Duration) time.Duration { return delay },
	})
	if !errors.Is(err, ErrReadySessionRecoveryUnsupported) || !errors.Is(err, substrateclient.ErrSessionTransient) {
		t.Fatalf("supervise() error = %v, want recovery-unsupported and transient causes", err)
	}
	if authorizer.calls != 1 || runs != 1 || waited {
		t.Fatalf("mint calls=%d session runs=%d waited=%v, want 1/1/false", authorizer.calls, runs, waited)
	}
	if !shutdownCalled {
		t.Fatal("Ready generation was not drained before fail-closed return")
	}
	if fmt.Sprint(generations) != "[101]" {
		t.Fatalf("factory generations = %v", generations)
	}
}

func TestSuperviseBacksOffBeforeReady(t *testing.T) {
	policy := testSlotPolicy("codex-native", 1)
	authorizer := &rotatingAuthorizer{
		policy:      policy,
		credentials: []string{"c2Vzc2lvbi0x", "c2Vzc2lvbi0y", "c2Vzc2lvbi0z"},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []time.Duration
	var receivedCredentials []string
	runs := 0
	err := supervise(ctx, nil, authorizer, testPlan("codex-native", 1), nil, supervisorDependencies{
		runSession: func(_ context.Context, _ externalproviderpb.ExternalProviderBrokerClient, _ string, grant *managed.SessionGrant, _ managed.ConnectAdvertisement, _ substrateclient.SessionBindingFactory) error {
			runs++
			credential, ok := grant.Credential()
			if !ok {
				t.Fatal("session attempt received a destroyed grant")
			}
			receivedCredentials = append(receivedCredentials, string(credential))
			for index := range credential {
				credential[index] = 0
			}
			grant.Destroy()
			if runs < 3 {
				return substrateclient.ErrSessionTransient
			}
			cancel()
			return context.Canceled
		},
		wait: func(_ context.Context, delay time.Duration) error {
			waits = append(waits, delay)
			return nil
		},
		jitter: func(delay time.Duration) time.Duration { return delay },
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("supervise() error = %v", err)
	}
	if got, want := fmt.Sprint(waits), fmt.Sprint([]time.Duration{initialReconnectDelay, 2 * initialReconnectDelay}); got != want {
		t.Fatalf("reconnect waits = %s, want %s", got, want)
	}
	if got, want := strings.Join(receivedCredentials, ","), "c2Vzc2lvbi0x,c2Vzc2lvbi0y,c2Vzc2lvbi0z"; got != want {
		t.Fatalf("session credentials = %q, want fresh grants %q", got, want)
	}
}

func TestSuperviseFailsClosedWithoutReconnect(t *testing.T) {
	for _, terminal := range []error{
		substrateclient.ErrSessionProtocol,
		substrateclient.ErrSessionBinding,
		errors.Join(substrateclient.ErrSessionTransient, substrateclient.ErrSessionCleanup),
		substrateclient.ErrSessionReplaced,
	} {
		t.Run(terminal.Error(), func(t *testing.T) {
			policy := testSlotPolicy("codex-native", 1)
			authorizer := &rotatingAuthorizer{policy: policy, credentials: []string{"c2Vzc2lvbi0x", "c2Vzc2lvbi0y"}}
			waited := false
			err := supervise(context.Background(), nil, authorizer, testPlan("codex-native", 1), nil, supervisorDependencies{
				runSession: func(_ context.Context, _ externalproviderpb.ExternalProviderBrokerClient, _ string, grant *managed.SessionGrant, _ managed.ConnectAdvertisement, _ substrateclient.SessionBindingFactory) error {
					grant.Destroy()
					return terminal
				},
				wait: func(context.Context, time.Duration) error {
					waited = true
					return nil
				},
				jitter: func(delay time.Duration) time.Duration { return delay },
			})
			if !errors.Is(err, terminal) || authorizer.calls != 1 || waited {
				t.Fatalf("supervise() = %v, mint calls=%d waited=%v", err, authorizer.calls, waited)
			}
		})
	}
}

func TestReconnectDelayIsBoundedAndJittered(t *testing.T) {
	delay := initialReconnectDelay
	for delay < maximumReconnectDelay {
		next := nextReconnectDelay(delay)
		if next <= delay || next > maximumReconnectDelay {
			t.Fatalf("nextReconnectDelay(%s) = %s", delay, next)
		}
		delay = next
	}
	if nextReconnectDelay(maximumReconnectDelay) != maximumReconnectDelay {
		t.Fatal("maximum reconnect delay was not capped")
	}
	for range 32 {
		jittered := jitterReconnectDelay(initialReconnectDelay)
		if jittered < initialReconnectDelay/2 || jittered > initialReconnectDelay {
			t.Fatalf("jitterReconnectDelay() = %s", jittered)
		}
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
