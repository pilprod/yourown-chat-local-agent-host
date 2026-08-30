// Package substrateclient adapts the public Substrate external-provider API to
// client-local's transport-neutral managed authority boundaries.
package substrateclient

import (
	"context"
	"errors"
	"fmt"

	"github.com/agent-substrate/substrate/pkg/proto/externalproviderpb"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const authorizationMetadataKey = "authorization"

// ErrBrokerTransient marks a sanitized Broker authentication RPC failure that
// may be retried with the durable registration credential. It never retains a
// peer status message, endpoint, registration identity, or credential.
var ErrBrokerTransient = errors.New("managed Substrate Broker is temporarily unavailable")

// authRPC is the narrow unary surface used for enrollment and session minting.
// Keeping Connect out of this interface prevents an authentication adapter from
// accidentally retaining a live-session credential.
type authRPC interface {
	Enroll(context.Context, *externalproviderpb.EnrollRequest, ...grpc.CallOption) (*externalproviderpb.EnrollResponse, error)
	MintSessionToken(context.Context, *externalproviderpb.MintSessionTokenRequest, ...grpc.CallOption) (*externalproviderpb.MintSessionTokenResponse, error)
}

// AuthBroker implements managed.AuthBroker over the public Substrate protobuf
// service. It never copies credentials into protobuf request fields.
type AuthBroker struct {
	rpc authRPC
}

// NewAuthBroker binds one generated Substrate Broker client.
func NewAuthBroker(rpc externalproviderpb.ExternalProviderBrokerClient) (*AuthBroker, error) {
	if rpc == nil {
		return nil, fmt.Errorf("managed Substrate authentication client is required")
	}
	return &AuthBroker{rpc: rpc}, nil
}

// Enroll performs exactly one exchange. All non-definitive failures are marked
// uncertain because the server may have consumed the single-use credential
// before the response was lost.
func (broker *AuthBroker) Enroll(ctx context.Context, credential *managed.EphemeralCredential) (managed.EnrollmentResult, error) {
	if broker == nil || broker.rpc == nil {
		return managed.EnrollmentResult{}, fmt.Errorf("managed Substrate authentication client is unavailable")
	}
	authorized, clearCredential, err := bearerContext(ctx, credential)
	if err != nil {
		return managed.EnrollmentResult{}, err
	}
	defer clearCredential()

	response, err := broker.rpc.Enroll(authorized, &externalproviderpb.EnrollRequest{})
	if err != nil {
		failure := sanitizedRPCError("Substrate enrollment", err)
		if definitiveEnrollmentFailure(err) {
			return managed.EnrollmentResult{}, failure
		}
		return managed.EnrollmentResult{}, fmt.Errorf("%w: %w", managed.ErrEnrollmentOutcomeUncertain, failure)
	}
	if response == nil {
		return managed.EnrollmentResult{}, fmt.Errorf("%w: Substrate enrollment returned no response", managed.ErrEnrollmentOutcomeUncertain)
	}
	policy, err := projectSlotPolicy(response.GetSlotPolicy())
	if err != nil {
		return managed.EnrollmentResult{}, fmt.Errorf("%w: invalid accepted Substrate slot policy: %v", managed.ErrEnrollmentOutcomeUncertain, err)
	}
	result, err := managed.NewEnrollmentResult(response.GetRegistrationUid(), response.GetRefreshCredential(), policy)
	if err != nil {
		return managed.EnrollmentResult{}, fmt.Errorf("%w: invalid accepted Substrate enrollment response: %v", managed.ErrEnrollmentOutcomeUncertain, err)
	}
	return result, nil
}

// MintSession rotates the registration's short-lived Connect credential. A
// failed mint may be repeated with the durable refresh credential, so it does
// not use the one-shot enrollment uncertainty sentinel.
func (broker *AuthBroker) MintSession(ctx context.Context, registrationUID string, credential *managed.EphemeralCredential) (managed.SessionGrant, error) {
	if broker == nil || broker.rpc == nil {
		return managed.SessionGrant{}, fmt.Errorf("managed Substrate authentication client is unavailable")
	}
	authorized, clearCredential, err := bearerContext(ctx, credential)
	if err != nil {
		return managed.SessionGrant{}, err
	}
	defer clearCredential()

	response, err := broker.rpc.MintSessionToken(authorized, &externalproviderpb.MintSessionTokenRequest{RegistrationUid: registrationUID})
	if err != nil {
		return managed.SessionGrant{}, sanitizedRPCError("Substrate session mint", err)
	}
	if response == nil || response.GetExpiresAt() == nil || !response.GetExpiresAt().IsValid() {
		return managed.SessionGrant{}, fmt.Errorf("Substrate session mint returned an invalid response")
	}
	policy, err := projectSlotPolicy(response.GetSlotPolicy())
	if err != nil {
		return managed.SessionGrant{}, fmt.Errorf("Substrate session mint returned an invalid slot policy: %w", err)
	}
	return managed.NewSessionGrant(response.GetSessionToken(), response.GetExpiresAt().AsTime(), policy)
}

func bearerContext(ctx context.Context, credential *managed.EphemeralCredential) (context.Context, func(), error) {
	if ctx == nil {
		return nil, func() {}, fmt.Errorf("managed Substrate RPC context is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, func() {}, err
	}
	bytes, ok := credential.Bytes()
	if !ok {
		return nil, func() {}, fmt.Errorf("managed Substrate RPC credential is required")
	}
	clear := func() {
		for index := range bytes {
			bytes[index] = 0
		}
	}
	// gRPC metadata requires an immutable string. Its lifetime is limited to
	// this call context and the value is never returned, formatted, or logged.
	value := "Bearer " + string(bytes)
	return metadata.NewOutgoingContext(ctx, metadata.Pairs(authorizationMetadataKey, value)), clear, nil
}

func projectSlotPolicy(policy *externalproviderpb.SlotCapabilityPolicy) (managed.SlotCapabilityPolicy, error) {
	if policy == nil {
		return managed.SlotCapabilityPolicy{}, fmt.Errorf("slot policy is required")
	}
	projected := managed.SlotCapabilityPolicy{
		Version:  policy.GetVersion(),
		Digest:   policy.GetDigest(),
		Profiles: make([]managed.SlotCapabilityProfile, len(policy.GetProfiles())),
	}
	for index, profile := range policy.GetProfiles() {
		if profile == nil {
			return managed.SlotCapabilityPolicy{}, fmt.Errorf("slot policy profile %d is missing", index)
		}
		projected.Profiles[index] = managed.SlotCapabilityProfile{
			ID:       profile.GetProfileId(),
			MaxSlots: profile.GetMaxSlots(),
		}
	}
	if err := managed.ValidateSlotCapabilityPolicy(projected); err != nil {
		return managed.SlotCapabilityPolicy{}, err
	}
	return projected, nil
}

func definitiveEnrollmentFailure(err error) bool {
	switch status.Code(err) {
	case codes.Unauthenticated, codes.PermissionDenied, codes.InvalidArgument, codes.FailedPrecondition:
		return true
	default:
		return false
	}
}

func sanitizedRPCError(operation string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s failed: %w", operation, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s failed: %w", operation, context.DeadlineExceeded)
	}
	code := status.Code(err)
	sanitized := fmt.Errorf("%s failed with gRPC status %s", operation, code)
	switch code {
	case codes.Unknown, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Internal, codes.Unavailable:
		return fmt.Errorf("%w: %v", ErrBrokerTransient, sanitized)
	default:
		return sanitized
	}
}

var _ managed.AuthBroker = (*AuthBroker)(nil)
