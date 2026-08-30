package substrateclient

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agent-substrate/substrate/pkg/proto/externalproviderpb"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	testPolicyDigest         = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testRegistration         = "registration-1"
	testEnrollmentCredential = "ZW5yb2xsbWVudF9jcmVkZW50aWFs"
	testRefreshCredential    = "cmVmcmVzaF9jcmVkZW50aWFs"
	testSessionCredential    = "c2Vzc2lvbl9jcmVkZW50aWFs"
)

type recordingAuthRPC struct {
	enrollResponse *externalproviderpb.EnrollResponse
	enrollErr      error
	mintResponse   *externalproviderpb.MintSessionTokenResponse
	mintErr        error
	enrollMetadata metadata.MD
	mintMetadata   metadata.MD
	mintRequest    *externalproviderpb.MintSessionTokenRequest
}

func (rpc *recordingAuthRPC) Enroll(ctx context.Context, _ *externalproviderpb.EnrollRequest, _ ...grpc.CallOption) (*externalproviderpb.EnrollResponse, error) {
	rpc.enrollMetadata, _ = metadata.FromOutgoingContext(ctx)
	return rpc.enrollResponse, rpc.enrollErr
}

func (rpc *recordingAuthRPC) MintSessionToken(ctx context.Context, request *externalproviderpb.MintSessionTokenRequest, _ ...grpc.CallOption) (*externalproviderpb.MintSessionTokenResponse, error) {
	rpc.mintMetadata, _ = metadata.FromOutgoingContext(ctx)
	rpc.mintRequest = request
	return rpc.mintResponse, rpc.mintErr
}

func TestAuthBrokerEnrollUsesMetadataAndProjectsPolicy(t *testing.T) {
	rpc := &recordingAuthRPC{enrollResponse: &externalproviderpb.EnrollResponse{
		RegistrationUid:   testRegistration,
		RefreshCredential: []byte(testRefreshCredential),
		SlotPolicy:        testSlotPolicy(),
	}}
	broker := &AuthBroker{rpc: rpc}
	credential := mustCredential(t, testEnrollmentCredential)
	defer credential.Destroy()

	result, err := broker.Enroll(context.Background(), &credential)
	if err != nil {
		t.Fatalf("Enroll() error = %v", err)
	}
	defer result.Destroy()
	if result.RegistrationUID != testRegistration {
		t.Fatalf("registration UID = %q", result.RegistrationUID)
	}
	if got := rpc.enrollMetadata.Get(authorizationMetadataKey); len(got) != 1 || got[0] != "Bearer "+testEnrollmentCredential {
		t.Fatalf("authorization metadata = %v", got)
	}
	policy := result.SlotPolicy()
	if len(policy.Profiles) != 1 || policy.Profiles[0].ID != "default" || policy.Profiles[0].MaxSlots != 4 {
		t.Fatalf("projected slot policy = %+v", policy)
	}
}

func TestAuthBrokerEnrollClassifiesAmbiguousFailureWithoutSecret(t *testing.T) {
	rpc := &recordingAuthRPC{enrollErr: status.Error(codes.Unavailable, "peer echoed "+testEnrollmentCredential)}
	broker := &AuthBroker{rpc: rpc}
	credential := mustCredential(t, testEnrollmentCredential)
	defer credential.Destroy()

	_, err := broker.Enroll(context.Background(), &credential)
	if !errors.Is(err, managed.ErrEnrollmentOutcomeUncertain) {
		t.Fatalf("Enroll() error = %v, want uncertainty sentinel", err)
	}
	if strings.Contains(err.Error(), testEnrollmentCredential) || strings.Contains(err.Error(), "peer echoed") {
		t.Fatalf("Enroll() error leaked peer text or credential: %v", err)
	}
}

func TestAuthBrokerEnrollDefinitiveAuthenticationFailure(t *testing.T) {
	rpc := &recordingAuthRPC{enrollErr: status.Error(codes.Unauthenticated, "rejected")}
	broker := &AuthBroker{rpc: rpc}
	credential := mustCredential(t, testEnrollmentCredential)
	defer credential.Destroy()

	_, err := broker.Enroll(context.Background(), &credential)
	if err == nil || errors.Is(err, managed.ErrEnrollmentOutcomeUncertain) {
		t.Fatalf("Enroll() error = %v, want definitive sanitized error", err)
	}
}

func TestAuthBrokerMintSession(t *testing.T) {
	expiresAt := time.Now().UTC().Add(5 * time.Minute).Truncate(time.Second)
	rpc := &recordingAuthRPC{mintResponse: &externalproviderpb.MintSessionTokenResponse{
		SessionToken: []byte(testSessionCredential),
		ExpiresAt:    timestamppb.New(expiresAt),
		SlotPolicy:   testSlotPolicy(),
	}}
	broker := &AuthBroker{rpc: rpc}
	credential := mustCredential(t, testRefreshCredential)
	defer credential.Destroy()

	grant, err := broker.MintSession(context.Background(), testRegistration, &credential)
	if err != nil {
		t.Fatalf("MintSession() error = %v", err)
	}
	defer grant.Destroy()
	if got := rpc.mintMetadata.Get(authorizationMetadataKey); len(got) != 1 || got[0] != "Bearer "+testRefreshCredential {
		t.Fatalf("authorization metadata = %v", got)
	}
	if rpc.mintRequest.GetRegistrationUid() != testRegistration {
		t.Fatalf("registration UID = %q", rpc.mintRequest.GetRegistrationUid())
	}
	if !grant.ExpiresAt().Equal(expiresAt) {
		t.Fatalf("grant expiry = %s, want %s", grant.ExpiresAt(), expiresAt)
	}
	bytes, ok := grant.Credential()
	if !ok || string(bytes) != testSessionCredential {
		t.Fatalf("session credential was not preserved")
	}
	for index := range bytes {
		bytes[index] = 0
	}
}

func TestAuthBrokerMintSessionClassifiesOnlyTransientStatuses(t *testing.T) {
	credential := mustCredential(t, testRefreshCredential)
	defer credential.Destroy()
	for _, test := range []struct {
		name      string
		code      codes.Code
		transient bool
	}{
		{name: "unavailable", code: codes.Unavailable, transient: true},
		{name: "resource exhausted", code: codes.ResourceExhausted, transient: true},
		{name: "unauthenticated", code: codes.Unauthenticated, transient: false},
		{name: "permission denied", code: codes.PermissionDenied, transient: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			rpc := &recordingAuthRPC{mintErr: status.Error(test.code, "peer detail "+testSessionCredential)}
			broker := &AuthBroker{rpc: rpc}
			_, err := broker.MintSession(context.Background(), testRegistration, &credential)
			if errors.Is(err, ErrBrokerTransient) != test.transient {
				t.Fatalf("MintSession() error = %v, transient=%v", err, errors.Is(err, ErrBrokerTransient))
			}
			if strings.Contains(err.Error(), "peer detail") || strings.Contains(err.Error(), testSessionCredential) {
				t.Fatalf("MintSession() error leaked peer detail: %v", err)
			}
		})
	}
}

func TestProjectSlotPolicyRejectsNoncanonicalProfiles(t *testing.T) {
	policy := testSlotPolicy()
	policy.Profiles = append(policy.Profiles, &externalproviderpb.SlotProfile{ProfileId: "default", MaxSlots: 1})
	if _, err := projectSlotPolicy(policy); err == nil {
		t.Fatal("projectSlotPolicy() accepted duplicate profile IDs")
	}
}

func mustCredential(t *testing.T, value string) managed.EphemeralCredential {
	t.Helper()
	credential, err := managed.NewEphemeralCredential([]byte(value))
	if err != nil {
		t.Fatalf("NewEphemeralCredential() error = %v", err)
	}
	return credential
}

func testSlotPolicy() *externalproviderpb.SlotCapabilityPolicy {
	return &externalproviderpb.SlotCapabilityPolicy{
		Version: 1,
		Digest:  testPolicyDigest,
		Profiles: []*externalproviderpb.SlotProfile{{
			ProfileId: "default",
			MaxSlots:  4,
		}},
	}
}
