package managed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/transport"
)

var (
	// ErrEnrollmentOutcomeUncertain is returned by an AuthBroker when an Enroll
	// request may have reached the provider but its response was lost. AuthFlow
	// maps it to ErrEnrollmentPersistenceUncertain and never retries.
	ErrEnrollmentOutcomeUncertain = errors.New("managed enrollment broker outcome is uncertain")

	// ErrEnrollmentPersistenceUncertain reports that the broker accepted or may
	// have accepted an enrollment, but the resulting durable local registration
	// could not be confirmed. The single-use enrollment credential must not be
	// retried.
	ErrEnrollmentPersistenceUncertain = errors.New("managed enrollment was accepted or may have been accepted but durable registration is uncertain")

	// ErrRegistrationRevoked reports that MintSession found an explicit local
	// revocation tombstone rather than an active refresh credential.
	ErrRegistrationRevoked = errors.New("managed registration is revoked")

	// ErrRegistrationClusterMismatch reports that durable credentials are bound
	// to a different cluster profile ID or revision from the AuthFlow using them.
	ErrRegistrationClusterMismatch = errors.New("managed registration belongs to a different trusted cluster profile binding")
)

// The public external-provider wire contract bounds session credentials to 15
// minutes. Comparing against the local clock can reject a valid grant when the
// clocks are skewed, but failing closed avoids accepting an unexpectedly broad
// credential. Managed clients therefore require time synchronization.
const maxSessionGrantLifetime = 15 * time.Minute

// EphemeralCredential owns a short-lived provider-protocol credential. Value
// copies share one secret wrapper so destroying any copy clears the backing
// bytes visible through every copy. Formatting and generic JSON serialization
// are always denied or redacted.
//
// Go and the operating system cannot guarantee removal of every historical
// copy. Call Destroy as soon as the credential is no longer needed.
type EphemeralCredential struct {
	secret *ephemeralSecret
}

type ephemeralSecret struct {
	mu    sync.Mutex
	bytes []byte
}

// NewEphemeralCredential validates and copies canonical unpadded-base64url
// credential bytes. The caller retains ownership of credential and should
// clear its own copy separately.
func NewEphemeralCredential(credential []byte) (EphemeralCredential, error) {
	if err := validateCanonicalCredentialBytes("managed ephemeral credential", credential); err != nil {
		return EphemeralCredential{}, err
	}
	return EphemeralCredential{secret: &ephemeralSecret{bytes: cloneSecret(credential)}}, nil
}

// Bytes returns a caller-owned copy. The boolean is false after Destroy or for
// a zero credential. Clear the returned bytes immediately after use.
func (credential *EphemeralCredential) Bytes() ([]byte, bool) {
	if credential == nil || credential.secret == nil {
		return nil, false
	}
	credential.secret.mu.Lock()
	defer credential.secret.mu.Unlock()
	if len(credential.secret.bytes) == 0 {
		return nil, false
	}
	return cloneSecret(credential.secret.bytes), true
}

// Destroy clears the shared backing bytes on a best-effort basis.
func (credential *EphemeralCredential) Destroy() {
	if credential == nil {
		return
	}
	if credential.secret != nil {
		credential.secret.mu.Lock()
		defer credential.secret.mu.Unlock()
		zeroSecret(credential.secret.bytes)
		credential.secret.bytes = nil
	}
}

func (credential *EphemeralCredential) validate() error {
	if credential == nil || credential.secret == nil {
		return fmt.Errorf("managed ephemeral credential is required")
	}
	credential.secret.mu.Lock()
	defer credential.secret.mu.Unlock()
	return validateCanonicalCredentialBytes("managed ephemeral credential", credential.secret.bytes)
}

// Format prevents fmt from reflecting secret bytes for any formatting verb.
func (EphemeralCredential) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed ephemeral credential [redacted]")
}

// MarshalJSON prevents a short-lived credential from entering an unrelated
// JSON document.
func (EphemeralCredential) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("managed ephemeral credential cannot be JSON encoded")
}

// UnmarshalJSON prevents generic JSON from constructing credential values.
func (*EphemeralCredential) UnmarshalJSON([]byte) error {
	return fmt.Errorf("managed ephemeral credential cannot be JSON decoded")
}

// EnrollmentResult is the accepted response from AuthBroker.Enroll. It owns
// the returned refresh credential until AuthFlow destroys it after creating a
// RegistrationState.
type EnrollmentResult struct {
	RegistrationUID   string
	RefreshCredential *EphemeralCredential
	slotPolicy        SlotCapabilityPolicy
}

// NewEnrollmentResult validates and copies one broker enrollment response.
func NewEnrollmentResult(registrationUID string, refreshCredential []byte, slotPolicy SlotCapabilityPolicy) (EnrollmentResult, error) {
	if err := validateRegistrationUID(registrationUID); err != nil {
		return EnrollmentResult{}, err
	}
	if err := ValidateSlotCapabilityPolicy(slotPolicy); err != nil {
		return EnrollmentResult{}, fmt.Errorf("managed enrollment slot capability policy: %w", err)
	}
	credential, err := NewEphemeralCredential(refreshCredential)
	if err != nil {
		return EnrollmentResult{}, fmt.Errorf("managed enrollment refresh credential: %w", err)
	}
	return EnrollmentResult{RegistrationUID: registrationUID, RefreshCredential: &credential, slotPolicy: slotPolicy.Clone()}, nil
}

// SlotPolicy returns an independent copy of the policy issued with enrollment.
func (result *EnrollmentResult) SlotPolicy() SlotCapabilityPolicy {
	if result == nil {
		return SlotCapabilityPolicy{}
	}
	return result.slotPolicy.Clone()
}

// Destroy clears the returned refresh credential.
func (result *EnrollmentResult) Destroy() {
	if result == nil {
		return
	}
	if result.RefreshCredential != nil {
		result.RefreshCredential.Destroy()
	}
	result.RefreshCredential = nil
}

// Format prevents an enrollment response from reflecting its credential.
func (EnrollmentResult) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed enrollment result [refresh credential redacted]")
}

// MarshalJSON blocks accidental serialization of an enrollment response.
func (EnrollmentResult) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("managed enrollment result cannot be JSON encoded")
}

// UnmarshalJSON blocks generic construction of an enrollment response.
func (*EnrollmentResult) UnmarshalJSON([]byte) error {
	return fmt.Errorf("managed enrollment result cannot be JSON decoded")
}

// SessionGrant owns one short-lived credential accepted by one Connect
// attempt. It is never persisted by AuthFlow.
type SessionGrant struct {
	expiresAt  time.Time
	credential *EphemeralCredential
	slotPolicy SlotCapabilityPolicy
}

// NewSessionGrant validates and copies a session credential and requires a
// nonzero expiry. AuthFlow additionally rejects a grant that is not in the
// future according to its local clock.
func NewSessionGrant(sessionCredential []byte, expiresAt time.Time, slotPolicy SlotCapabilityPolicy) (SessionGrant, error) {
	if expiresAt.IsZero() {
		return SessionGrant{}, fmt.Errorf("managed session grant expiry is required")
	}
	if err := ValidateSlotCapabilityPolicy(slotPolicy); err != nil {
		return SessionGrant{}, fmt.Errorf("managed session slot capability policy: %w", err)
	}
	credential, err := NewEphemeralCredential(sessionCredential)
	if err != nil {
		return SessionGrant{}, fmt.Errorf("managed session credential: %w", err)
	}
	return SessionGrant{expiresAt: expiresAt.UTC(), credential: &credential, slotPolicy: slotPolicy.Clone()}, nil
}

// ExpiresAt returns the broker-provided session expiry in UTC.
func (grant *SessionGrant) ExpiresAt() time.Time {
	if grant == nil {
		return time.Time{}
	}
	return grant.expiresAt
}

// SlotPolicy returns an independent copy of the immutable policy repeated by
// the session-mint response.
func (grant *SessionGrant) SlotPolicy() SlotCapabilityPolicy {
	if grant == nil {
		return SlotCapabilityPolicy{}
	}
	return grant.slotPolicy.Clone()
}

// Credential returns a caller-owned session credential copy. Clear the copy
// immediately after attaching it to the one Connect attempt.
func (grant *SessionGrant) Credential() ([]byte, bool) {
	if grant == nil || grant.credential == nil {
		return nil, false
	}
	return grant.credential.Bytes()
}

// Destroy clears the shared session credential backing bytes.
func (grant *SessionGrant) Destroy() {
	if grant == nil {
		return
	}
	if grant.credential != nil {
		grant.credential.Destroy()
	}
	grant.credential = nil
}

func (grant *SessionGrant) validate(now time.Time) error {
	if grant == nil || grant.credential == nil {
		return fmt.Errorf("managed session grant is required")
	}
	if err := grant.credential.validate(); err != nil {
		return fmt.Errorf("managed session grant credential: %w", err)
	}
	if grant.expiresAt.IsZero() || !grant.expiresAt.After(now) {
		return fmt.Errorf("managed session grant is expired")
	}
	if grant.expiresAt.Sub(now) > maxSessionGrantLifetime {
		return fmt.Errorf("managed session grant lifetime exceeds %s", maxSessionGrantLifetime)
	}
	if err := ValidateSlotCapabilityPolicy(grant.slotPolicy); err != nil {
		return fmt.Errorf("managed session grant slot capability policy: %w", err)
	}
	return nil
}

// Format prevents fmt from reflecting the session credential.
func (SessionGrant) Format(output fmt.State, _ rune) {
	_, _ = io.WriteString(output, "managed session grant [credential redacted]")
}

// MarshalJSON blocks accidental serialization of a session grant.
func (SessionGrant) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("managed session grant cannot be JSON encoded")
}

// UnmarshalJSON blocks generic construction of a session grant.
func (*SessionGrant) UnmarshalJSON([]byte) error {
	return fmt.Errorf("managed session grant cannot be JSON decoded")
}

// AuthBroker is the provider-neutral authentication boundary. Implementations
// may translate these operations to the public Substrate broker API later, but
// this package deliberately contains no protobuf, endpoint, TLS, or network
// types. Implementations must not retain credential pointers after returning.
// If an Enroll transport failure occurs after the request may have reached the
// provider, the returned error must wrap ErrEnrollmentOutcomeUncertain. A
// definitive authentication rejection must not wrap that sentinel.
type AuthBroker interface {
	Enroll(context.Context, *EphemeralCredential) (EnrollmentResult, error)
	MintSession(context.Context, string, *EphemeralCredential) (SessionGrant, error)
}

// RegistrationRepository is the create-only durable state boundary required
// by AuthFlow. RegistrationStore implements it.
type RegistrationRepository interface {
	Load() (RegistrationState, error)
	Create(*RegistrationState) error
}

// AuthFlow coordinates a single durable registration and transient session
// authentication for one cluster profile. Do not copy an AuthFlow after first
// use; its enrollment mutex serializes the preflight and one-shot exchange.
type AuthFlow struct {
	broker                 AuthBroker
	registrations          RegistrationRepository
	clusterProfileID       string
	clusterProfileRevision string
	now                    func() time.Time

	enrollmentMu sync.Mutex
}

// NewAuthFlow constructs an authentication flow using the local system clock.
func NewAuthFlow(broker AuthBroker, registrations RegistrationRepository, clusterProfileID, clusterProfileRevision string) (*AuthFlow, error) {
	return newAuthFlow(broker, registrations, clusterProfileID, clusterProfileRevision, time.Now)
}

func newAuthFlow(broker AuthBroker, registrations RegistrationRepository, clusterProfileID, clusterProfileRevision string, now func() time.Time) (*AuthFlow, error) {
	if broker == nil || registrations == nil || now == nil {
		return nil, fmt.Errorf("managed authentication flow dependencies are incomplete")
	}
	parsedClusterID, err := transport.ParseClusterID(clusterProfileID)
	if err != nil {
		return nil, fmt.Errorf("managed authentication cluster profile ID: %w", err)
	}
	if err := validateClusterProfileRevision(clusterProfileRevision); err != nil {
		return nil, fmt.Errorf("managed authentication cluster profile revision: %w", err)
	}
	return &AuthFlow{
		broker:                 broker,
		registrations:          registrations,
		clusterProfileID:       parsedClusterID.String(),
		clusterProfileRevision: clusterProfileRevision,
		now:                    now,
	}, nil
}

// Enroll performs one preflight and at most one broker exchange. It always
// destroys enrollmentCredential before returning. A successful broker response
// is persisted create-only; any later failure is explicitly uncertain and the
// single-use enrollment credential must not be retried.
func (flow *AuthFlow) Enroll(ctx context.Context, enrollmentCredential *EphemeralCredential) error {
	if enrollmentCredential != nil {
		defer enrollmentCredential.Destroy()
	}
	if flow == nil || flow.broker == nil || flow.registrations == nil || flow.now == nil {
		return fmt.Errorf("managed authentication flow is not initialized")
	}
	if ctx == nil {
		return fmt.Errorf("managed enrollment context is required")
	}
	if err := enrollmentCredential.validate(); err != nil {
		return fmt.Errorf("managed enrollment credential: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	flow.enrollmentMu.Lock()
	defer flow.enrollmentMu.Unlock()

	preexisting, err := flow.registrations.Load()
	defer preexisting.Destroy()
	if err == nil {
		return ErrRegistrationExists
	}
	if !errors.Is(err, ErrRegistrationNotFound) {
		return fmt.Errorf("preflight managed registration state: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	result, err := flow.broker.Enroll(ctx, enrollmentCredential)
	if err != nil {
		result.Destroy()
		if errors.Is(err, ErrEnrollmentOutcomeUncertain) {
			return enrollmentPersistenceUncertain(fmt.Errorf("broker enrollment response was not confirmed: %w", err))
		}
		return fmt.Errorf("exchange managed enrollment credential: %w", err)
	}
	defer result.Destroy()

	if err := validateRegistrationUID(result.RegistrationUID); err != nil {
		return enrollmentPersistenceUncertain(err)
	}
	if result.RefreshCredential == nil {
		return enrollmentPersistenceUncertain(fmt.Errorf("broker response contains no refresh credential"))
	}
	refreshCredential, ok := result.RefreshCredential.Bytes()
	if !ok {
		return enrollmentPersistenceUncertain(fmt.Errorf("broker response contains an invalid refresh credential"))
	}
	defer zeroSecret(refreshCredential)
	policy := result.SlotPolicy()
	if err := ValidateSlotCapabilityPolicy(policy); err != nil {
		return enrollmentPersistenceUncertain(fmt.Errorf("validate accepted managed slot capability policy: %w", err))
	}
	state, err := NewRegistrationState(result.RegistrationUID, flow.clusterProfileID, flow.clusterProfileRevision, refreshCredential, policy)
	if err != nil {
		return enrollmentPersistenceUncertain(fmt.Errorf("validate accepted managed registration: %w", err))
	}
	defer state.Destroy()
	if err := flow.registrations.Create(&state); err != nil {
		return enrollmentPersistenceUncertain(fmt.Errorf("persist accepted managed registration: %w", err))
	}
	return nil
}

// MintSession loads the durable refresh credential only for one broker call
// and returns a validated, in-memory-only SessionGrant. It never updates or
// persists registration or session state. Callers that need to open Connect
// must use MintSessionForRegistration so the Hello identity comes from the
// exact durable state used for the mint exchange.
func (flow *AuthFlow) MintSession(ctx context.Context) (SessionGrant, error) {
	_, grant, err := flow.MintSessionForRegistration(ctx)
	return grant, err
}

// MintSessionForRegistration returns the exact registration identity whose
// refresh credential authorized the returned grant. Keeping both values in
// one operation prevents a Connect caller from reloading a different durable
// identity between MintSession and Hello construction.
func (flow *AuthFlow) MintSessionForRegistration(ctx context.Context) (string, SessionGrant, error) {
	if flow == nil || flow.broker == nil || flow.registrations == nil || flow.now == nil {
		return "", SessionGrant{}, fmt.Errorf("managed authentication flow is not initialized")
	}
	if ctx == nil {
		return "", SessionGrant{}, fmt.Errorf("managed session context is required")
	}
	if err := ctx.Err(); err != nil {
		return "", SessionGrant{}, err
	}

	state, err := flow.registrations.Load()
	defer state.Destroy()
	if err != nil {
		return "", SessionGrant{}, fmt.Errorf("load managed registration for session: %w", err)
	}
	if err := validateRegistrationState(&state, true); err != nil {
		return "", SessionGrant{}, fmt.Errorf("validate managed registration for session: %w", err)
	}
	if state.Revoked() {
		return "", SessionGrant{}, ErrRegistrationRevoked
	}
	if state.ClusterProfileID != flow.clusterProfileID || state.ClusterProfileRevision != flow.clusterProfileRevision {
		return "", SessionGrant{}, fmt.Errorf("%w: durable binding differs from the trusted profile", ErrRegistrationClusterMismatch)
	}
	registeredPolicy, ok := state.SlotPolicy()
	if !ok {
		return "", SessionGrant{}, fmt.Errorf("managed registration has no slot capability policy")
	}
	refreshBytes, ok := state.RefreshCredential()
	if !ok {
		return "", SessionGrant{}, fmt.Errorf("managed registration has no active refresh credential")
	}
	refreshCredential, err := NewEphemeralCredential(refreshBytes)
	zeroSecret(refreshBytes)
	if err != nil {
		return "", SessionGrant{}, fmt.Errorf("load managed refresh credential: %w", err)
	}
	defer refreshCredential.Destroy()
	if err := ctx.Err(); err != nil {
		return "", SessionGrant{}, err
	}

	grant, err := flow.broker.MintSession(ctx, state.RegistrationUID, &refreshCredential)
	if err != nil {
		grant.Destroy()
		return "", SessionGrant{}, fmt.Errorf("mint managed session credential: %w", err)
	}
	if err := grant.validate(flow.now()); err != nil {
		grant.Destroy()
		return "", SessionGrant{}, fmt.Errorf("validate managed session grant: %w", err)
	}
	if !grant.SlotPolicy().Equal(registeredPolicy) {
		grant.Destroy()
		return "", SessionGrant{}, fmt.Errorf("managed session grant slot capability policy differs from enrollment")
	}
	return state.RegistrationUID, grant, nil
}

func enrollmentPersistenceUncertain(cause error) error {
	return fmt.Errorf("%w; do not retry the single-use enrollment credential: %w", ErrEnrollmentPersistenceUncertain, cause)
}

var (
	_ fmt.Formatter          = EphemeralCredential{}
	_ json.Marshaler         = EphemeralCredential{}
	_ json.Unmarshaler       = (*EphemeralCredential)(nil)
	_ fmt.Formatter          = EnrollmentResult{}
	_ json.Marshaler         = EnrollmentResult{}
	_ json.Unmarshaler       = (*EnrollmentResult)(nil)
	_ fmt.Formatter          = SessionGrant{}
	_ json.Marshaler         = SessionGrant{}
	_ json.Unmarshaler       = (*SessionGrant)(nil)
	_ RegistrationRepository = (*RegistrationStore)(nil)
)
