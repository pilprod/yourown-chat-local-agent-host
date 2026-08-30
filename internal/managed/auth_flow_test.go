package managed

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEphemeralCredentialRedactsCopiesAndDestroysSharedSecret(t *testing.T) {
	source := registrationTestCredential("ephemeral-secret-do-not-print")
	want := append([]byte(nil), source...)
	credential, err := NewEphemeralCredential(source)
	if err != nil {
		t.Fatal(err)
	}
	source[0] = 'X'

	first, ok := credential.Bytes()
	if !ok || !bytes.Equal(first, want) {
		t.Fatalf("Bytes() = %q, %v", first, ok)
	}
	first[0] = 'Y'
	second, ok := credential.Bytes()
	if !ok || !bytes.Equal(second, want) {
		t.Fatal("Bytes returned shared mutable storage")
	}
	zeroSecret(first)
	zeroSecret(second)

	for _, format := range []string{"%s", "%v", "%+v", "%#v", "%q", "%x"} {
		formatted := fmt.Sprintf(format, credential)
		if strings.Contains(formatted, string(want)) || !strings.Contains(formatted, "redacted") {
			t.Fatalf("format %q exposed or failed to redact credential: %q", format, formatted)
		}
	}
	if _, err := json.Marshal(credential); err == nil || !strings.Contains(err.Error(), "cannot be JSON encoded") {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var decoded EphemeralCredential
	if err := json.Unmarshal([]byte(`"secret"`), &decoded); err == nil || !strings.Contains(err.Error(), "cannot be JSON decoded") {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	shared := credential
	shared.Destroy()
	if secret, ok := credential.Bytes(); ok || secret != nil {
		t.Fatal("Destroy on a value copy did not clear the shared credential")
	}
	credential.Destroy()
}

func TestEphemeralCredentialValidation(t *testing.T) {
	tests := [][]byte{
		nil,
		{},
		[]byte("abc def"),
		[]byte("YWJj="),
		[]byte("ab"),
		[]byte(strings.Repeat("A", maxRefreshCredentialBytes+1)),
	}
	for _, raw := range tests {
		credential, err := NewEphemeralCredential(raw)
		credential.Destroy()
		if err == nil || !strings.Contains(err.Error(), "canonical unpadded base64url") {
			t.Fatalf("NewEphemeralCredential(%q) error = %v", raw, err)
		}
	}
}

func TestEphemeralCredentialConcurrentReadAndDestroy(t *testing.T) {
	credential, err := NewEphemeralCredential(registrationTestCredential("concurrent-credential"))
	if err != nil {
		t.Fatal(err)
	}
	shared := credential
	start := make(chan struct{})
	var workers sync.WaitGroup
	for range 16 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			for range 100 {
				copied, _ := shared.Bytes()
				zeroSecret(copied)
			}
		}()
	}
	close(start)
	credential.Destroy()
	workers.Wait()
	if copied, ok := shared.Bytes(); ok || copied != nil {
		t.Fatal("credential remained available after concurrent Destroy")
	}
}

func TestSessionGrantRedactsValidatesAndDestroys(t *testing.T) {
	now := time.Date(2026, 8, 27, 2, 0, 0, 0, time.FixedZone("test", -3*60*60))
	token := registrationTestCredential("session-secret-do-not-print")
	sourcePolicy := slotPolicyForTest("codex-native", 1)
	grant, err := NewSessionGrant(token, now.Add(5*time.Minute), sourcePolicy)
	if err != nil {
		t.Fatal(err)
	}
	sourcePolicy.Profiles[0].ID = "mutated-at-source"
	if err := grant.validate(now); err != nil {
		t.Fatal(err)
	}
	if !grant.ExpiresAt().Equal(now.Add(5*time.Minute)) || grant.ExpiresAt().Location() != time.UTC {
		t.Fatalf("ExpiresAt() = %v", grant.ExpiresAt())
	}
	policy := grant.SlotPolicy()
	policy.Profiles[0].ID = "mutated"
	if !grant.SlotPolicy().Equal(slotPolicyForTest("codex-native", 1)) {
		t.Fatal("SlotPolicy returned shared mutable storage")
	}
	credential, ok := grant.Credential()
	if !ok || !bytes.Equal(credential, token) {
		t.Fatalf("Credential() = %q, %v", credential, ok)
	}
	zeroSecret(credential)
	for _, formatted := range []string{fmt.Sprintf("%v", grant), fmt.Sprintf("%#v", grant)} {
		if strings.Contains(formatted, string(token)) || !strings.Contains(formatted, "redacted") {
			t.Fatalf("formatted grant exposed credential: %q", formatted)
		}
	}
	if _, err := json.Marshal(grant); err == nil || !strings.Contains(err.Error(), "cannot be JSON encoded") {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	shared := grant
	shared.Destroy()
	if credential, ok := grant.Credential(); ok || credential != nil {
		t.Fatal("Destroy on a value copy did not clear the shared session credential")
	}
	grant.Destroy()

	if invalid, err := NewSessionGrant(token, time.Time{}, slotPolicyForTest("codex-native", 1)); err == nil || invalid.credential != nil {
		t.Fatalf("NewSessionGrant(zero expiry) = %v, %v", invalid, err)
	}
	if invalid, err := NewSessionGrant(token, now.Add(time.Minute), SlotCapabilityPolicy{}); err == nil || invalid.credential != nil {
		t.Fatalf("NewSessionGrant(invalid policy) = %v, %v", invalid, err)
	}
	expired, err := NewSessionGrant(token, now.Add(-time.Second), slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer expired.Destroy()
	if err := expired.validate(now); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired.validate() error = %v", err)
	}
	maximum, err := NewSessionGrant(token, now.Add(maxSessionGrantLifetime), slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer maximum.Destroy()
	if err := maximum.validate(now); err != nil {
		t.Fatalf("maximum session lifetime rejected: %v", err)
	}
	tooLong, err := NewSessionGrant(token, now.Add(maxSessionGrantLifetime+time.Nanosecond), slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer tooLong.Destroy()
	if err := tooLong.validate(now); err == nil || !strings.Contains(err.Error(), "lifetime exceeds") {
		t.Fatalf("tooLong.validate() error = %v", err)
	}
}

func TestAuthFlowEnrollPersistsOnlyDurableRegistration(t *testing.T) {
	store, root := newAuthTestStore(t)
	enrollmentToken := registrationTestCredential("single-use-enrollment-token")
	refreshToken := registrationTestCredential("durable-refresh-token")
	sourcePolicy := slotPolicyForTest("codex-native", 1)
	result, err := NewEnrollmentResult("registration-01", refreshToken, sourcePolicy)
	if err != nil {
		t.Fatal(err)
	}
	sourcePolicy.Profiles[0].ID = "mutated-at-source"
	broker := &fakeAuthBroker{}
	broker.enroll = func(_ context.Context, credential *EphemeralCredential) (EnrollmentResult, error) {
		got, ok := credential.Bytes()
		if !ok || !bytes.Equal(got, enrollmentToken) {
			t.Fatalf("broker enrollment credential = %q, %v", got, ok)
		}
		zeroSecret(got)
		broker.retainEnrollmentCredential(credential)
		broker.retainEnrollmentResult(&result)
		return result, nil
	}
	flow := mustNewAuthFlow(t, broker, store, "cluster-01", authTestNow)
	credential, err := NewEphemeralCredential(enrollmentToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := flow.Enroll(context.Background(), &credential); err != nil {
		t.Fatal(err)
	}
	assertCredentialDestroyed(t, &credential)
	assertCredentialDestroyed(t, broker.retainedEnrollmentCredential())
	if retained := broker.retainedEnrollmentResult(); retained == nil || retained.RefreshCredential == nil {
		t.Fatal("broker did not retain test enrollment result")
	} else {
		assertCredentialDestroyed(t, retained.RefreshCredential)
	}
	if broker.enrollCallCount() != 1 {
		t.Fatalf("Enroll calls = %d", broker.enrollCallCount())
	}

	stored, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	defer stored.Destroy()
	storedRefresh, ok := stored.RefreshCredential()
	if !ok || stored.RegistrationUID != "registration-01" || stored.ClusterProfileID != "cluster-01" || stored.ClusterProfileRevision != testClusterProfileRevision || !bytes.Equal(storedRefresh, refreshToken) {
		t.Fatalf("stored registration = %v", stored)
	}
	zeroSecret(storedRefresh)
	storedPolicy, ok := stored.SlotPolicy()
	if !ok || !storedPolicy.Equal(slotPolicyForTest("codex-native", 1)) {
		t.Fatalf("stored slot policy = %#v, %v", storedPolicy, ok)
	}

	raw := readRegistrationFile(t, filepath.Join(root, registrationStateFileName))
	defer zeroSecret(raw)
	assertSecretAbsent(t, raw, enrollmentToken)
	if !bytes.Contains(raw, []byte(base64.RawURLEncoding.EncodeToString(refreshToken))) {
		t.Fatal("durable registration did not contain the encoded refresh credential")
	}
}

func TestAuthFlowRequiresExactTrustedClusterProfilePair(t *testing.T) {
	store, _ := newAuthTestStore(t)
	broker := &fakeAuthBroker{}
	if _, err := newAuthFlow(broker, store, "Cluster-01", testClusterProfileRevision, authTestNow); err == nil || !strings.Contains(err.Error(), "cluster profile ID") {
		t.Fatalf("newAuthFlow(invalid ID) error = %v", err)
	}
	for _, revision := range []string{"", "sha256:ABC", "sha256:" + strings.Repeat("A", 64)} {
		if _, err := newAuthFlow(broker, store, "cluster-01", revision, authTestNow); err == nil || !strings.Contains(err.Error(), "profile revision") {
			t.Fatalf("newAuthFlow(revision=%q) error = %v", revision, err)
		}
	}
}

func TestAuthFlowEnrollPreflightBlocksExistingStateAndTombstone(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		t.Run(fmt.Sprintf("revoked-%t", revoked), func(t *testing.T) {
			store, _ := newAuthTestStore(t)
			state := authTestRegistration(t, "registration-existing", "cluster-01", "existing-refresh")
			defer state.Destroy()
			if err := store.Create(&state); err != nil {
				t.Fatal(err)
			}
			if revoked {
				if err := store.Revoke(); err != nil {
					t.Fatal(err)
				}
			}
			broker := &fakeAuthBroker{}
			flow := mustNewAuthFlow(t, broker, store, "cluster-01", authTestNow)
			credential := mustEphemeralCredential(t, "unused-enrollment")
			err := flow.Enroll(context.Background(), &credential)
			assertCredentialDestroyed(t, &credential)
			if !errors.Is(err, ErrRegistrationExists) {
				t.Fatalf("Enroll() error = %v", err)
			}
			if broker.enrollCallCount() != 0 {
				t.Fatalf("broker Enroll calls = %d", broker.enrollCallCount())
			}
		})
	}
}

func TestAuthFlowEnrollDoesNotRetryBrokerFailure(t *testing.T) {
	store, _ := newAuthTestStore(t)
	brokerFailure := errors.New("temporary broker failure")
	broker := &fakeAuthBroker{enroll: func(context.Context, *EphemeralCredential) (EnrollmentResult, error) {
		return EnrollmentResult{}, brokerFailure
	}}
	flow := mustNewAuthFlow(t, broker, store, "cluster-01", authTestNow)
	credential := mustEphemeralCredential(t, "one-shot-enrollment")
	err := flow.Enroll(context.Background(), &credential)
	assertCredentialDestroyed(t, &credential)
	if !errors.Is(err, brokerFailure) || errors.Is(err, ErrEnrollmentPersistenceUncertain) {
		t.Fatalf("Enroll() error = %v", err)
	}
	if broker.enrollCallCount() != 1 {
		t.Fatalf("broker Enroll calls = %d, want 1", broker.enrollCallCount())
	}
	if _, err := store.Load(); !errors.Is(err, ErrRegistrationNotFound) {
		t.Fatalf("Load() error = %v", err)
	}
}

func TestAuthFlowEnrollMapsAmbiguousBrokerOutcomeWithoutRetry(t *testing.T) {
	store, _ := newAuthTestStore(t)
	transportFailure := errors.New("response lost")
	broker := &fakeAuthBroker{enroll: func(context.Context, *EphemeralCredential) (EnrollmentResult, error) {
		return EnrollmentResult{}, fmt.Errorf("%w: %w", ErrEnrollmentOutcomeUncertain, transportFailure)
	}}
	flow := mustNewAuthFlow(t, broker, store, "cluster-01", authTestNow)
	credential := mustEphemeralCredential(t, "ambiguous-enrollment")
	err := flow.Enroll(context.Background(), &credential)
	assertCredentialDestroyed(t, &credential)
	if !errors.Is(err, ErrEnrollmentPersistenceUncertain) || !errors.Is(err, ErrEnrollmentOutcomeUncertain) || !errors.Is(err, transportFailure) {
		t.Fatalf("Enroll() error = %v", err)
	}
	if !strings.Contains(err.Error(), "do not retry") || broker.enrollCallCount() != 1 {
		t.Fatalf("Enroll() error=%v calls=%d", err, broker.enrollCallCount())
	}
	if _, err := store.Load(); !errors.Is(err, ErrRegistrationNotFound) {
		t.Fatalf("Load() error = %v", err)
	}
}

func TestAuthFlowEnrollMarksPostAcceptanceFailuresUncertain(t *testing.T) {
	persistFailure := errors.New("durability failed")
	tests := []struct {
		name   string
		result func(t *testing.T) EnrollmentResult
		repo   RegistrationRepository
		cause  error
	}{
		{
			name: "invalid response",
			result: func(t *testing.T) EnrollmentResult {
				return EnrollmentResult{RegistrationUID: "invalid registration"}
			},
			repo:  &fakeRegistrationRepository{loadErr: ErrRegistrationNotFound},
			cause: nil,
		},
		{
			name: "create failure",
			result: func(t *testing.T) EnrollmentResult {
				result, err := NewEnrollmentResult("registration-01", registrationTestCredential("refresh-after-accept"), slotPolicyForTest("codex-native", 1))
				if err != nil {
					t.Fatal(err)
				}
				return result
			},
			repo:  &fakeRegistrationRepository{loadErr: ErrRegistrationNotFound, createErr: persistFailure},
			cause: persistFailure,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := test.result(t)
			broker := &fakeAuthBroker{enroll: func(context.Context, *EphemeralCredential) (EnrollmentResult, error) {
				brokerResult := result
				return brokerResult, nil
			}}
			flow := mustNewAuthFlow(t, broker, test.repo, "cluster-01", authTestNow)
			credential := mustEphemeralCredential(t, "accepted-enrollment")
			err := flow.Enroll(context.Background(), &credential)
			assertCredentialDestroyed(t, &credential)
			if !errors.Is(err, ErrEnrollmentPersistenceUncertain) || !strings.Contains(err.Error(), "do not retry") {
				t.Fatalf("Enroll() error = %v", err)
			}
			if test.cause != nil && !errors.Is(err, test.cause) {
				t.Fatalf("Enroll() error does not wrap cause: %v", err)
			}
			if broker.enrollCallCount() != 1 {
				t.Fatalf("broker Enroll calls = %d", broker.enrollCallCount())
			}
		})
	}
}

func TestAuthFlowConcurrentEnrollConsumesOneCredential(t *testing.T) {
	store, _ := newAuthTestStore(t)
	broker := &fakeAuthBroker{enroll: func(context.Context, *EphemeralCredential) (EnrollmentResult, error) {
		return NewEnrollmentResult("registration-concurrent", registrationTestCredential("concurrent-refresh"), slotPolicyForTest("codex-native", 1))
	}}
	flow := mustNewAuthFlow(t, broker, store, "cluster-01", authTestNow)

	const callers = 24
	credentials := make([]EphemeralCredential, callers)
	for index := range credentials {
		credentials[index] = mustEphemeralCredential(t, fmt.Sprintf("enrollment-%02d", index))
	}
	start := make(chan struct{})
	errorsByCaller := make(chan error, callers)
	var workers sync.WaitGroup
	for index := range credentials {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			<-start
			errorsByCaller <- flow.Enroll(context.Background(), &credentials[index])
		}(index)
	}
	close(start)
	workers.Wait()
	close(errorsByCaller)

	successes := 0
	exists := 0
	for err := range errorsByCaller {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrRegistrationExists):
			exists++
		default:
			t.Fatalf("concurrent Enroll() error = %v", err)
		}
	}
	if successes != 1 || exists != callers-1 || broker.enrollCallCount() != 1 {
		t.Fatalf("successes=%d exists=%d broker-calls=%d", successes, exists, broker.enrollCallCount())
	}
	for index := range credentials {
		assertCredentialDestroyed(t, &credentials[index])
	}
}

func TestAuthFlowMintSessionUsesRefreshTransiently(t *testing.T) {
	store, root := newAuthTestStore(t)
	refreshToken := registrationTestCredential("stored-refresh")
	state, err := NewRegistrationState("registration-01", "cluster-01", testClusterProfileRevision, refreshToken, slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Destroy()
	if err := store.Create(&state); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, registrationStateFileName)
	before := readRegistrationFile(t, statePath)
	defer zeroSecret(before)

	sessionToken := registrationTestCredential("short-lived-session")
	expiresAt := authTestNow().Add(10 * time.Minute)
	broker := &fakeAuthBroker{}
	broker.mint = func(_ context.Context, registrationUID string, credential *EphemeralCredential) (SessionGrant, error) {
		if registrationUID != "registration-01" {
			t.Fatalf("registration UID = %q", registrationUID)
		}
		got, ok := credential.Bytes()
		if !ok || !bytes.Equal(got, refreshToken) {
			t.Fatalf("mint refresh credential = %q, %v", got, ok)
		}
		zeroSecret(got)
		broker.retainMintCredential(credential)
		return NewSessionGrant(sessionToken, expiresAt, slotPolicyForTest("codex-native", 1))
	}
	flow := mustNewAuthFlow(t, broker, store, "cluster-01", authTestNow)
	registrationUID, grant, err := flow.MintSessionForRegistration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer grant.Destroy()
	if registrationUID != "registration-01" {
		t.Fatalf("session registration UID = %q", registrationUID)
	}
	assertCredentialDestroyed(t, broker.retainedMintCredential())
	if broker.mintCallCount() != 1 || !grant.ExpiresAt().Equal(expiresAt) {
		t.Fatalf("mint calls=%d expiry=%v", broker.mintCallCount(), grant.ExpiresAt())
	}
	gotSession, ok := grant.Credential()
	if !ok || !bytes.Equal(gotSession, sessionToken) {
		t.Fatalf("session credential = %q, %v", gotSession, ok)
	}
	zeroSecret(gotSession)

	after := readRegistrationFile(t, statePath)
	defer zeroSecret(after)
	if !bytes.Equal(before, after) {
		t.Fatal("MintSession changed durable registration state")
	}
	assertSecretAbsent(t, after, sessionToken)
}

func TestAuthFlowMintSessionGuardsDurableBinding(t *testing.T) {
	tests := []struct {
		name      string
		configure func(t *testing.T, store *RegistrationStore)
		clusterID string
		want      error
	}{
		{name: "missing", configure: func(*testing.T, *RegistrationStore) {}, clusterID: "cluster-01", want: ErrRegistrationNotFound},
		{
			name: "revoked",
			configure: func(t *testing.T, store *RegistrationStore) {
				state := authTestRegistration(t, "registration-01", "cluster-01", "revoked-refresh")
				defer state.Destroy()
				if err := store.Create(&state); err != nil {
					t.Fatal(err)
				}
				if err := store.Revoke(); err != nil {
					t.Fatal(err)
				}
			},
			clusterID: "cluster-01",
			want:      ErrRegistrationRevoked,
		},
		{
			name: "cluster mismatch",
			configure: func(t *testing.T, store *RegistrationStore) {
				state := authTestRegistration(t, "registration-01", "cluster-other", "other-refresh")
				defer state.Destroy()
				if err := store.Create(&state); err != nil {
					t.Fatal(err)
				}
			},
			clusterID: "cluster-01",
			want:      ErrRegistrationClusterMismatch,
		},
		{
			name: "profile revision mismatch",
			configure: func(t *testing.T, store *RegistrationStore) {
				state := authTestRegistrationWithRevision(t, "registration-01", "cluster-01", "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "other-revision-refresh")
				defer state.Destroy()
				if err := store.Create(&state); err != nil {
					t.Fatal(err)
				}
			},
			clusterID: "cluster-01",
			want:      ErrRegistrationClusterMismatch,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, _ := newAuthTestStore(t)
			test.configure(t, store)
			broker := &fakeAuthBroker{}
			flow := mustNewAuthFlow(t, broker, store, test.clusterID, authTestNow)
			grant, err := flow.MintSession(context.Background())
			grant.Destroy()
			if !errors.Is(err, test.want) {
				t.Fatalf("MintSession() error = %v, want %v", err, test.want)
			}
			if broker.mintCallCount() != 0 {
				t.Fatalf("broker MintSession calls = %d", broker.mintCallCount())
			}
		})
	}
}

func TestAuthFlowMintSessionRejectsAndDestroysInvalidBrokerGrant(t *testing.T) {
	store, _ := newAuthTestStore(t)
	state := authTestRegistration(t, "registration-01", "cluster-01", "stored-refresh")
	defer state.Destroy()
	if err := store.Create(&state); err != nil {
		t.Fatal(err)
	}
	sessionToken := registrationTestCredential("expired-session")
	returned, err := NewSessionGrant(sessionToken, authTestNow().Add(-time.Second), slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	broker := &fakeAuthBroker{mint: func(context.Context, string, *EphemeralCredential) (SessionGrant, error) {
		return returned, nil
	}}
	flow := mustNewAuthFlow(t, broker, store, "cluster-01", authTestNow)
	grant, err := flow.MintSession(context.Background())
	grant.Destroy()
	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("MintSession() error = %v", err)
	}
	if credential, ok := returned.Credential(); ok || credential != nil {
		t.Fatal("invalid returned grant was not destroyed")
	}
}

func TestAuthFlowMintSessionRejectsPolicyReplacement(t *testing.T) {
	tests := []struct {
		name   string
		policy SlotCapabilityPolicy
	}{
		{name: "profile ID", policy: slotPolicyForTest("claude-native", 1)},
		{name: "digest", policy: func() SlotCapabilityPolicy {
			policy := slotPolicyForTest("codex-native", 1)
			policy.Digest = strings.Repeat("b", 64)
			return policy
		}()},
		{name: "maximum slots", policy: slotPolicyForTest("codex-native", 2)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, _ := newAuthTestStore(t)
			state := authTestRegistration(t, "registration-01", "cluster-01", "stored-refresh")
			defer state.Destroy()
			if err := store.Create(&state); err != nil {
				t.Fatal(err)
			}
			returned, err := NewSessionGrant(
				registrationTestCredential("policy-replacement-session"),
				authTestNow().Add(time.Minute),
				test.policy,
			)
			if err != nil {
				t.Fatal(err)
			}
			broker := &fakeAuthBroker{mint: func(context.Context, string, *EphemeralCredential) (SessionGrant, error) {
				return returned, nil
			}}
			flow := mustNewAuthFlow(t, broker, store, "cluster-01", authTestNow)
			grant, err := flow.MintSession(context.Background())
			grant.Destroy()
			if err == nil || !strings.Contains(err.Error(), "differs from enrollment") {
				t.Fatalf("MintSession() error = %v", err)
			}
			if credential, ok := returned.Credential(); ok || credential != nil {
				t.Fatal("policy-replacement grant was not destroyed")
			}
		})
	}
}

func TestAuthFlowMintSessionDestroysGrantReturnedWithError(t *testing.T) {
	store, _ := newAuthTestStore(t)
	state := authTestRegistration(t, "registration-01", "cluster-01", "stored-refresh")
	defer state.Destroy()
	if err := store.Create(&state); err != nil {
		t.Fatal(err)
	}
	brokerFailure := errors.New("mint failed")
	returned, err := NewSessionGrant(registrationTestCredential("discarded-session"), authTestNow().Add(time.Minute), slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	broker := &fakeAuthBroker{mint: func(context.Context, string, *EphemeralCredential) (SessionGrant, error) {
		return returned, brokerFailure
	}}
	flow := mustNewAuthFlow(t, broker, store, "cluster-01", authTestNow)
	grant, err := flow.MintSession(context.Background())
	grant.Destroy()
	if !errors.Is(err, brokerFailure) {
		t.Fatalf("MintSession() error = %v", err)
	}
	if credential, ok := returned.Credential(); ok || credential != nil {
		t.Fatal("grant returned with error was not destroyed")
	}
}

func TestAuthFlowCancelledContextDoesNotCallBroker(t *testing.T) {
	store, _ := newAuthTestStore(t)
	broker := &fakeAuthBroker{}
	flow := mustNewAuthFlow(t, broker, store, "cluster-01", authTestNow)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	credential := mustEphemeralCredential(t, "cancelled-enrollment")
	if err := flow.Enroll(ctx, &credential); !errors.Is(err, context.Canceled) {
		t.Fatalf("Enroll() error = %v", err)
	}
	assertCredentialDestroyed(t, &credential)
	if broker.enrollCallCount() != 0 {
		t.Fatalf("broker Enroll calls = %d", broker.enrollCallCount())
	}
	grant, err := flow.MintSession(ctx)
	grant.Destroy()
	if !errors.Is(err, context.Canceled) || broker.mintCallCount() != 0 {
		t.Fatalf("MintSession() error = %v calls=%d", err, broker.mintCallCount())
	}
}

func TestRegistrationStoreCreateNeverReplacesExistingState(t *testing.T) {
	store, _ := newAuthTestStore(t)
	first := authTestRegistration(t, "registration-first", "cluster-01", "first-refresh")
	defer first.Destroy()
	if err := store.Create(&first); err != nil {
		t.Fatal(err)
	}
	second := authTestRegistration(t, "registration-second", "cluster-01", "second-refresh")
	defer second.Destroy()
	if err := store.Create(&second); !errors.Is(err, ErrRegistrationExists) {
		t.Fatalf("second Create() error = %v", err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Destroy()
	if loaded.RegistrationUID != first.RegistrationUID {
		t.Fatalf("Create replaced registration with %q", loaded.RegistrationUID)
	}
	if err := store.Revoke(); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(&second); !errors.Is(err, ErrRegistrationExists) {
		t.Fatalf("Create over tombstone error = %v", err)
	}
}

func TestRegistrationStoreCreateFailsClosedOnInvalidPrimary(t *testing.T) {
	store, root := newAuthTestStore(t)
	primary := filepath.Join(root, registrationStateFileName)
	if err := os.WriteFile(primary, []byte("corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := authTestRegistration(t, "registration-01", "cluster-01", "refresh")
	defer state.Destroy()
	if err := store.Create(&state); err == nil || !strings.Contains(err.Error(), "mode 0600") {
		t.Fatalf("Create() error = %v", err)
	}
	raw, err := os.ReadFile(primary)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "corrupt" {
		t.Fatalf("Create replaced invalid primary with %q", raw)
	}
}

func TestRegistrationStoreConcurrentCreatePublishesOneState(t *testing.T) {
	store, _ := newAuthTestStore(t)
	const callers = 32
	states := make([]RegistrationState, callers)
	for index := range states {
		states[index] = authTestRegistration(t, fmt.Sprintf("registration-%02d", index), "cluster-01", fmt.Sprintf("refresh-%02d", index))
		defer states[index].Destroy()
	}
	start := make(chan struct{})
	results := make(chan error, callers)
	var workers sync.WaitGroup
	for index := range states {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			<-start
			results <- store.Create(&states[index])
		}(index)
	}
	close(start)
	workers.Wait()
	close(results)
	successes := 0
	exists := 0
	for err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrRegistrationExists) {
			exists++
		} else {
			t.Fatalf("Create() error = %v", err)
		}
	}
	if successes != 1 || exists != callers-1 {
		t.Fatalf("successes=%d exists=%d", successes, exists)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	loaded.Destroy()
}

type fakeAuthBroker struct {
	mu sync.Mutex

	enroll func(context.Context, *EphemeralCredential) (EnrollmentResult, error)
	mint   func(context.Context, string, *EphemeralCredential) (SessionGrant, error)

	enrollCalls atomic.Int32
	mintCalls   atomic.Int32

	enrollmentCredential *EphemeralCredential
	enrollmentResult     *EnrollmentResult
	mintCredential       *EphemeralCredential
}

func (broker *fakeAuthBroker) Enroll(ctx context.Context, credential *EphemeralCredential) (EnrollmentResult, error) {
	broker.enrollCalls.Add(1)
	if broker.enroll == nil {
		return EnrollmentResult{}, errors.New("unexpected Enroll")
	}
	return broker.enroll(ctx, credential)
}

func (broker *fakeAuthBroker) MintSession(ctx context.Context, registrationUID string, credential *EphemeralCredential) (SessionGrant, error) {
	broker.mintCalls.Add(1)
	if broker.mint == nil {
		return SessionGrant{}, errors.New("unexpected MintSession")
	}
	return broker.mint(ctx, registrationUID, credential)
}

func (broker *fakeAuthBroker) enrollCallCount() int { return int(broker.enrollCalls.Load()) }
func (broker *fakeAuthBroker) mintCallCount() int   { return int(broker.mintCalls.Load()) }

func (broker *fakeAuthBroker) retainEnrollmentCredential(credential *EphemeralCredential) {
	broker.mu.Lock()
	defer broker.mu.Unlock()
	broker.enrollmentCredential = credential
}

func (broker *fakeAuthBroker) retainedEnrollmentCredential() *EphemeralCredential {
	broker.mu.Lock()
	defer broker.mu.Unlock()
	return broker.enrollmentCredential
}

func (broker *fakeAuthBroker) retainEnrollmentResult(result *EnrollmentResult) {
	broker.mu.Lock()
	defer broker.mu.Unlock()
	broker.enrollmentResult = result
}

func (broker *fakeAuthBroker) retainedEnrollmentResult() *EnrollmentResult {
	broker.mu.Lock()
	defer broker.mu.Unlock()
	return broker.enrollmentResult
}

func (broker *fakeAuthBroker) retainMintCredential(credential *EphemeralCredential) {
	broker.mu.Lock()
	defer broker.mu.Unlock()
	broker.mintCredential = credential
}

func (broker *fakeAuthBroker) retainedMintCredential() *EphemeralCredential {
	broker.mu.Lock()
	defer broker.mu.Unlock()
	return broker.mintCredential
}

type fakeRegistrationRepository struct {
	loadState RegistrationState
	loadErr   error
	createErr error
}

func (repository *fakeRegistrationRepository) Load() (RegistrationState, error) {
	return repository.loadState, repository.loadErr
}

func (repository *fakeRegistrationRepository) Create(*RegistrationState) error {
	return repository.createErr
}

func newAuthTestStore(t *testing.T) (*RegistrationStore, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "registration")
	store, err := NewRegistrationStore(root)
	if err != nil {
		t.Fatal(err)
	}
	return store, root
}

func mustNewAuthFlow(t *testing.T, broker AuthBroker, registrations RegistrationRepository, clusterProfileID string, now func() time.Time) *AuthFlow {
	t.Helper()
	flow, err := newAuthFlow(broker, registrations, clusterProfileID, testClusterProfileRevision, now)
	if err != nil {
		t.Fatal(err)
	}
	return flow
}

func mustEphemeralCredential(t *testing.T, seed string) EphemeralCredential {
	t.Helper()
	credential, err := NewEphemeralCredential(registrationTestCredential(seed))
	if err != nil {
		t.Fatal(err)
	}
	return credential
}

func authTestRegistration(t *testing.T, registrationUID, clusterProfileID, seed string) RegistrationState {
	return authTestRegistrationWithRevision(t, registrationUID, clusterProfileID, testClusterProfileRevision, seed)
}

func authTestRegistrationWithRevision(t *testing.T, registrationUID, clusterProfileID, clusterProfileRevision, seed string) RegistrationState {
	t.Helper()
	state, err := NewRegistrationState(registrationUID, clusterProfileID, clusterProfileRevision, registrationTestCredential(seed), slotPolicyForTest("codex-native", 1))
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func authTestNow() time.Time {
	return time.Date(2026, 8, 27, 5, 0, 0, 0, time.UTC)
}

func assertCredentialDestroyed(t *testing.T, credential *EphemeralCredential) {
	t.Helper()
	if credential == nil {
		t.Fatal("expected a retained credential")
	}
	if copied, ok := credential.Bytes(); ok || copied != nil {
		zeroSecret(copied)
		t.Fatal("credential was not destroyed")
	}
}

func assertSecretAbsent(t *testing.T, payload, secret []byte) {
	t.Helper()
	if bytes.Contains(payload, secret) {
		t.Fatal("payload contains a raw transient credential")
	}
	encoded := []byte(base64.RawURLEncoding.EncodeToString(secret))
	defer zeroSecret(encoded)
	if bytes.Contains(payload, encoded) {
		t.Fatal("payload contains an encoded transient credential")
	}
}
