package substrateclient

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/agent-substrate/substrate/pkg/proto/externalproviderpb"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	externalProviderProtocolVersion uint32 = 3
	maximumWireMessageBytes                = 1 << 20
	maximumReadyOpenChannels        uint32 = 65535
	maximumReadyDataBytes           uint32 = 65536
	maximumAdvertisedSlots                 = 256
	maximumIdentityBytes                   = 253
	maximumChannelTextBytes                = 1024

	// A session retains channel IDs so a peer cannot reuse an ID after a
	// terminal transition. This local ceiling keeps that protocol tombstone set
	// bounded even when a peer rapidly opens and closes channels.
	rememberedChannelLimit = 65536
	// Data is copied before Recv continues. Exhausting this per-channel bound
	// resets only that byte stream instead of blocking the whole Connect RPC.
	executionReceiveQueueDepth = 16
	// Every frame, including Hello, crosses this single bounded sender.
	sessionSendQueueDepth = 256
	executionCloseTimeout = 5 * time.Second
	// A managed launcher may have a declarative stop timeout of up to five
	// minutes. The post-session binding must receive enough time to prove that
	// every owned process/container is gone before a replacement can start.
	sessionBindingCleanupTimeout = 5*time.Minute + 15*time.Second
)

var (
	externalIdentityPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._~-]{0,251}[A-Za-z0-9])?$`)

	// ErrSessionProtocol reports an invalid peer frame without retaining peer
	// payloads, reset reasons, or acknowledgement text in the returned error.
	ErrSessionProtocol = errors.New("managed Substrate session protocol violation")
	// ErrExecutionReset reports that the broker reset an accepted execution
	// stream. The untrusted peer reason is deliberately discarded.
	ErrExecutionReset = errors.New("managed Substrate execution stream was reset")
	// ErrExecutionBackpressure reports a local bounded receive-queue overflow.
	ErrExecutionBackpressure = errors.New("managed Substrate execution receive queue is full")
	// ErrSessionClosed reports a transport-neutral local session shutdown.
	ErrSessionClosed = errors.New("managed Substrate session is closed")
	// ErrSessionBinding reports a local post-Ready slot binding failure without
	// exposing private paths, executables, or runtime policy diagnostics.
	ErrSessionBinding = errors.New("managed Substrate session binding failed")
	// ErrSessionCleanup reports that one or more locally owned runtimes could
	// not be stopped definitively after the Connect stream ended.
	ErrSessionCleanup = errors.New("managed Substrate session cleanup failed")
	// ErrSessionTransient marks a sanitized transport failure. A supervisor may
	// mint a fresh grant only if the attempt never reached Ready. Once a Ready
	// generation is lost, its local binding drains and recovery fails closed
	// until the cluster can replay the exact existing Run desired state.
	ErrSessionTransient = errors.New("managed Substrate session transport is temporarily unavailable")
	// ErrSessionReplaced reports Broker ABORTED fencing by a newer generation.
	// It is intentionally not reconnectable: automatically taking the
	// generation back would make two clients sharing one registration livelock.
	ErrSessionReplaced = errors.New("managed Substrate session was replaced")
	// ErrActorEgressRejected reports a bounded server rejection without
	// retaining the peer-supplied acknowledgement text.
	ErrActorEgressRejected = errors.New("managed Substrate Actor egress was rejected")
	// ErrActorEgressUnavailable reports that an authenticated Actor egress
	// tunnel could not be established. Credential, TLS, and CONNECT details are
	// deliberately not exposed to callers or logs.
	ErrActorEgressUnavailable = errors.New("managed Substrate Actor egress is unavailable")
)

// ExecutionAcceptor serves one broker-opened EXECUTION_GRPC byte stream. The
// callback owns conn for its invocation and must return when ctx is cancelled
// or conn is closed. Returning, including after a panic, closes the channel.
// The callback error is intentionally not propagated into session diagnostics.
type ExecutionAcceptor func(ctx context.Context, conn net.Conn) error

// ActorIngressAcceptor serves one broker-opened ACTOR_INGRESS byte stream for
// the exact active runtime in an advertised slot. The broker has already
// fenced the Actor UID, Worker assignment, and provider session generation;
// the callback must never reconnect the stream to a replacement runtime.
type ActorIngressAcceptor func(ctx context.Context, conn net.Conn) error

// SessionAcceptors keeps the execution-control and Actor data planes explicit.
// EXECUTION_GRPC is mandatory for every advertised slot. ACTOR_INGRESS may be
// omitted only by compatibility callers that intentionally reject runtime
// traffic while preserving their existing Connect behavior.
type SessionAcceptors struct {
	ExecutionGRPC map[string]ExecutionAcceptor
	ActorIngress  map[string]ActorIngressAcceptor
}

// SessionBinding is created only after the Broker has assigned the exact
// provider-session generation. Shutdown is called exactly once after all
// logical channels have been closed, on every terminal session path.
type SessionBinding struct {
	Acceptors SessionAcceptors
	Shutdown  func(context.Context) error
}

// ActorEgressDialer opens one actor-authenticated CONNECT tunnel through the
// fixed cluster gateway. destination is sent only after mTLS succeeds and is
// never copied into OpenChannel.
type ActorEgressDialer interface {
	DialActorEgress(context.Context, string, ActorEgressIdentity, string) (net.Conn, error)
}

// ActorEgressIdentity is the exact active local Activation identity expected
// in the server-signed actor certificate.
type ActorEgressIdentity struct {
	Atespace string
	Name     string
	UID      string
}

// SessionBindingFactory binds local slot controllers to the exact generation
// returned in the first Ready frame. It must not start a replacement session
// or retain the short-lived Connect credential.
type SessionBindingFactory func(context.Context, uint64, ActorEgressDialer) (SessionBinding, error)

// RunSession consumes one short-lived SessionGrant and runs one authenticated
// ExternalProviderBroker.Connect stream until its context or transport ends.
// The token is attached only as Bearer metadata; Hello contains only the
// registration identity and sorted, policy-bound slot declarations.
func RunSession(
	ctx context.Context,
	rpc externalproviderpb.ExternalProviderBrokerClient,
	registrationUID string,
	grant *managed.SessionGrant,
	advertisement managed.ConnectAdvertisement,
	acceptors map[string]ExecutionAcceptor,
) error {
	return runSession(ctx, rpc, registrationUID, grant, advertisement, SessionAcceptors{ExecutionGRPC: acceptors}, false)
}

// RunSessionWithAcceptors runs the complete managed ExternalSlot session,
// including the cluster-to-local Actor ingress data plane.
func RunSessionWithAcceptors(
	ctx context.Context,
	rpc externalproviderpb.ExternalProviderBrokerClient,
	registrationUID string,
	grant *managed.SessionGrant,
	advertisement managed.ConnectAdvertisement,
	acceptors SessionAcceptors,
) error {
	return runSession(ctx, rpc, registrationUID, grant, advertisement, acceptors, true)
}

// RunSessionWithBindingFactory establishes Connect before constructing slot
// controllers, then supplies the exact Broker generation to the factory. This
// is the managed native/Docker entrypoint; compatibility callers keep using
// RunSession or RunSessionWithAcceptors.
func RunSessionWithBindingFactory(
	ctx context.Context,
	rpc externalproviderpb.ExternalProviderBrokerClient,
	registrationUID string,
	grant *managed.SessionGrant,
	advertisement managed.ConnectAdvertisement,
	factory SessionBindingFactory,
) error {
	if factory == nil {
		if grant != nil {
			grant.Destroy()
		}
		return fmt.Errorf("managed Substrate session binding factory is required")
	}
	return runSessionFactory(ctx, rpc, registrationUID, grant, advertisement, factory)
}

func runSession(
	ctx context.Context,
	rpc externalproviderpb.ExternalProviderBrokerClient,
	registrationUID string,
	grant *managed.SessionGrant,
	advertisement managed.ConnectAdvertisement,
	acceptors SessionAcceptors,
	requireActorIngress bool,
) error {
	if grant != nil {
		defer grant.Destroy()
	}
	if ctx == nil {
		return fmt.Errorf("managed Substrate session context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if rpc == nil {
		return fmt.Errorf("managed Substrate session client is required")
	}

	prepared, err := prepareSessionAcceptors(registrationUID, grant, advertisement, acceptors, requireActorIngress)
	if err != nil {
		return err
	}
	return connectSession(ctx, rpc, grant, prepared, nil)
}

func runSessionFactory(
	ctx context.Context,
	rpc externalproviderpb.ExternalProviderBrokerClient,
	registrationUID string,
	grant *managed.SessionGrant,
	advertisement managed.ConnectAdvertisement,
	factory SessionBindingFactory,
) error {
	if grant != nil {
		defer grant.Destroy()
	}
	if ctx == nil {
		return fmt.Errorf("managed Substrate session context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if rpc == nil {
		return fmt.Errorf("managed Substrate session client is required")
	}
	prepared, err := prepareSessionIdentity(registrationUID, grant, advertisement)
	if err != nil {
		return err
	}
	return connectSession(ctx, rpc, grant, prepared, factory)
}

func connectSession(
	ctx context.Context,
	rpc externalproviderpb.ExternalProviderBrokerClient,
	grant *managed.SessionGrant,
	prepared preparedSession,
	factory SessionBindingFactory,
) error {
	credential, ok := grant.Credential()
	if !ok {
		return fmt.Errorf("managed Substrate session credential is required")
	}
	defer zeroBytes(credential)

	// Replace rather than append so a caller-supplied authorization value can
	// never create duplicate credentials on the Connect RPC. The live session
	// and execution callbacks use a separate child context with authorization
	// removed; only the gRPC stream context receives the short-lived token.
	outgoing, _ := metadata.FromOutgoingContext(ctx)
	outgoing = outgoing.Copy()
	outgoing.Delete(authorizationMetadataKey)
	localContext := metadata.NewOutgoingContext(ctx, outgoing)
	sessionContext, cancel := context.WithCancelCause(localContext)
	authorizedMetadata := outgoing.Copy()
	authorizedMetadata.Set(authorizationMetadataKey, "Bearer "+string(credential))
	authorized := metadata.NewOutgoingContext(sessionContext, authorizedMetadata)
	stream, err := rpc.Connect(authorized)
	zeroBytes(credential)
	grant.Destroy()
	if err != nil {
		cancel(ErrSessionClosed)
		return sanitizedConnectError(err)
	}
	session := newLiveSession(sessionContext, cancel, stream, prepared)
	shutdownBinding, runErr := session.run(factory)
	session.shutdown()
	if shutdownBinding != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), sessionBindingCleanupTimeout)
		cleanupErr := shutdownBinding(cleanupCtx)
		cleanupCancel()
		if cleanupErr != nil {
			return errors.Join(runErr, ErrSessionCleanup)
		}
	}
	return runErr
}

type preparedSession struct {
	registrationUID    string
	policyDigest       string
	slots              []managed.AdvertisedSlot
	slotSet            map[string]struct{}
	executionAcceptors map[string]ExecutionAcceptor
	ingressAcceptors   map[string]ActorIngressAcceptor
}

func prepareSession(
	registrationUID string,
	grant *managed.SessionGrant,
	advertisement managed.ConnectAdvertisement,
	acceptors map[string]ExecutionAcceptor,
) (preparedSession, error) {
	return prepareSessionAcceptors(registrationUID, grant, advertisement, SessionAcceptors{ExecutionGRPC: acceptors}, false)
}

func prepareSessionWithAcceptors(
	registrationUID string,
	grant *managed.SessionGrant,
	advertisement managed.ConnectAdvertisement,
	acceptors SessionAcceptors,
) (preparedSession, error) {
	return prepareSessionAcceptors(registrationUID, grant, advertisement, acceptors, true)
}

func prepareSessionAcceptors(
	registrationUID string,
	grant *managed.SessionGrant,
	advertisement managed.ConnectAdvertisement,
	acceptors SessionAcceptors,
	requireActorIngress bool,
) (preparedSession, error) {
	prepared, err := prepareSessionIdentity(registrationUID, grant, advertisement)
	if err != nil {
		return preparedSession{}, err
	}
	if err := bindSessionAcceptors(&prepared, acceptors, requireActorIngress); err != nil {
		return preparedSession{}, err
	}
	return prepared, nil
}

func prepareSessionIdentity(
	registrationUID string,
	grant *managed.SessionGrant,
	advertisement managed.ConnectAdvertisement,
) (preparedSession, error) {
	if !validExternalIdentity(registrationUID) {
		return preparedSession{}, fmt.Errorf("managed Substrate registration UID is invalid")
	}
	if grant == nil {
		return preparedSession{}, fmt.Errorf("managed Substrate session grant is required")
	}
	if expiresAt := grant.ExpiresAt(); expiresAt.IsZero() || !expiresAt.After(time.Now()) {
		return preparedSession{}, fmt.Errorf("managed Substrate session grant is expired")
	}
	policy := grant.SlotPolicy()
	if err := managed.ValidateSlotCapabilityPolicy(policy); err != nil {
		return preparedSession{}, fmt.Errorf("managed Substrate session slot policy is invalid: %w", err)
	}
	if advertisement.PolicyDigest == "" || advertisement.PolicyDigest != policy.Digest {
		return preparedSession{}, fmt.Errorf("managed Substrate advertisement does not match the session slot policy")
	}
	if len(advertisement.Slots) == 0 || len(advertisement.Slots) > maximumAdvertisedSlots {
		return preparedSession{}, fmt.Errorf("managed Substrate advertisement must contain between 1 and %d slots", maximumAdvertisedSlots)
	}

	profiles := make(map[string]uint32, len(policy.Profiles))
	for _, profile := range policy.Profiles {
		profiles[profile.ID] = profile.MaxSlots
	}
	slots := slices.Clone(advertisement.Slots)
	slices.SortFunc(slots, func(left, right managed.AdvertisedSlot) int {
		if left.SlotID < right.SlotID {
			return -1
		}
		if left.SlotID > right.SlotID {
			return 1
		}
		return 0
	})
	slotSet := make(map[string]struct{}, len(slots))
	profileCounts := make(map[string]uint32, len(profiles))
	for index, slot := range slots {
		if !validExternalIdentity(slot.SlotID) || !validExternalIdentity(slot.SlotProfileID) {
			return preparedSession{}, fmt.Errorf("managed Substrate advertisement contains an invalid slot declaration")
		}
		if index > 0 && slots[index-1].SlotID == slot.SlotID {
			return preparedSession{}, fmt.Errorf("managed Substrate advertisement contains duplicate slot IDs")
		}
		maximum, issued := profiles[slot.SlotProfileID]
		if !issued {
			return preparedSession{}, fmt.Errorf("managed Substrate advertisement selects an unissued slot profile")
		}
		profileCounts[slot.SlotProfileID]++
		if profileCounts[slot.SlotProfileID] > maximum {
			return preparedSession{}, fmt.Errorf("managed Substrate advertisement exceeds its issued slot profile")
		}
		slotSet[slot.SlotID] = struct{}{}
	}
	return preparedSession{
		registrationUID: registrationUID,
		policyDigest:    advertisement.PolicyDigest,
		slots:           slots,
		slotSet:         slotSet,
	}, nil
}

func bindSessionAcceptors(prepared *preparedSession, acceptors SessionAcceptors, requireActorIngress bool) error {
	if prepared == nil || len(prepared.slotSet) == 0 {
		return fmt.Errorf("managed Substrate session identity is unavailable")
	}
	slotSet := prepared.slotSet
	ownedExecution := make(map[string]ExecutionAcceptor, len(acceptors.ExecutionGRPC))
	if len(acceptors.ExecutionGRPC) != len(slotSet) {
		return fmt.Errorf("managed Substrate execution acceptors must exactly match advertised slots")
	}
	for slotID, acceptor := range acceptors.ExecutionGRPC {
		if _, advertised := slotSet[slotID]; !advertised || acceptor == nil {
			return fmt.Errorf("managed Substrate execution acceptors must exactly match advertised slots")
		}
		ownedExecution[slotID] = acceptor
	}
	ownedIngress := make(map[string]ActorIngressAcceptor, len(acceptors.ActorIngress))
	if len(acceptors.ActorIngress) != len(slotSet) && (requireActorIngress || len(acceptors.ActorIngress) != 0) {
		return fmt.Errorf("managed Substrate Actor ingress acceptors must exactly match advertised slots")
	}
	for slotID, acceptor := range acceptors.ActorIngress {
		if _, advertised := slotSet[slotID]; !advertised || acceptor == nil {
			return fmt.Errorf("managed Substrate Actor ingress acceptors must exactly match advertised slots")
		}
		ownedIngress[slotID] = acceptor
	}
	prepared.executionAcceptors = ownedExecution
	prepared.ingressAcceptors = ownedIngress
	return nil
}

func validExternalIdentity(value string) bool {
	return len(value) > 0 && len(value) <= maximumIdentityBytes && externalIdentityPattern.MatchString(value)
}

type clientSendRequest struct {
	ctx    context.Context
	frame  *externalproviderpb.ClientFrame
	result chan error
}

type liveSession struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	stream externalproviderpb.ExternalProviderBroker_ConnectClient
	config preparedSession

	sendQueue  chan clientSendRequest
	senderDone chan struct{}
	opMu       sync.Mutex
	closeOnce  sync.Once
	acceptors  sync.WaitGroup

	stateMu        sync.Mutex
	generation     uint64
	maxOpen        uint32
	maxData        uint32
	activeChannels uint32
	nextClientID   uint64
	channels       map[uint64]*executionChannel
}

func newLiveSession(
	ctx context.Context,
	cancel context.CancelCauseFunc,
	stream externalproviderpb.ExternalProviderBroker_ConnectClient,
	config preparedSession,
) *liveSession {
	session := &liveSession{
		ctx:          ctx,
		cancel:       cancel,
		stream:       stream,
		config:       config,
		sendQueue:    make(chan clientSendRequest, sessionSendQueueDepth),
		senderDone:   make(chan struct{}),
		nextClientID: 1,
		channels:     make(map[uint64]*executionChannel),
	}
	go session.runSender()
	return session
}

func (session *liveSession) run(factory SessionBindingFactory) (func(context.Context) error, error) {
	helloSlots := make([]*externalproviderpb.ExternalSlot, len(session.config.slots))
	for index, slot := range session.config.slots {
		helloSlots[index] = &externalproviderpb.ExternalSlot{
			SlotId:    slot.SlotID,
			ProfileId: slot.SlotProfileID,
		}
	}
	hello := &externalproviderpb.ClientFrame{
		SessionGeneration: 0,
		Frame: &externalproviderpb.ClientFrame_Hello{Hello: &externalproviderpb.ConnectHello{
			RegistrationUid:  session.config.registrationUID,
			Slots:            helloSlots,
			ProtocolVersion:  externalProviderProtocolVersion,
			SlotPolicyDigest: session.config.policyDigest,
		}},
	}
	if proto.Size(hello) > maximumWireMessageBytes {
		return nil, fmt.Errorf("managed Substrate Connect Hello exceeds the wire limit")
	}
	if err := session.sendFrame(session.ctx, hello); err != nil {
		return nil, err
	}

	first, err := session.stream.Recv()
	if err != nil {
		return nil, session.receiveError(err)
	}
	if err := session.acceptReady(first); err != nil {
		return nil, err
	}
	var shutdownBinding func(context.Context) error
	if factory != nil {
		session.stateMu.Lock()
		generation := session.generation
		session.stateMu.Unlock()
		binding, err := factory(session.ctx, generation, session)
		shutdownBinding = binding.Shutdown
		if err != nil {
			return shutdownBinding, ErrSessionBinding
		}
		if shutdownBinding == nil {
			return nil, ErrSessionBinding
		}
		if err := bindSessionAcceptors(&session.config, binding.Acceptors, true); err != nil {
			return shutdownBinding, err
		}
	}

	for {
		frame, err := session.stream.Recv()
		if err != nil {
			return shutdownBinding, session.receiveError(err)
		}
		if err := session.applyServerFrame(frame); err != nil {
			return shutdownBinding, err
		}
	}
}

func (session *liveSession) acceptReady(frame *externalproviderpb.ServerFrame) error {
	if frame == nil || proto.Size(frame) > maximumWireMessageBytes {
		return protocolViolation("invalid first server frame")
	}
	readyMember, ok := frame.GetFrame().(*externalproviderpb.ServerFrame_Ready)
	if !ok || readyMember == nil || readyMember.Ready == nil || frame.GetSessionGeneration() == 0 {
		return protocolViolation("first server frame is not Ready")
	}
	ready := readyMember.Ready
	if ready.GetMaxOpenChannels() == 0 || ready.GetMaxOpenChannels() > maximumReadyOpenChannels ||
		ready.GetMaxDataBytes() == 0 || ready.GetMaxDataBytes() > maximumReadyDataBytes {
		return protocolViolation("Ready limits are invalid")
	}
	session.stateMu.Lock()
	session.generation = frame.GetSessionGeneration()
	session.maxOpen = ready.GetMaxOpenChannels()
	session.maxData = ready.GetMaxDataBytes()
	session.stateMu.Unlock()
	return nil
}

func (session *liveSession) applyServerFrame(frame *externalproviderpb.ServerFrame) error {
	if frame == nil || proto.Size(frame) > maximumWireMessageBytes {
		return protocolViolation("invalid server frame")
	}
	session.stateMu.Lock()
	generation := session.generation
	session.stateMu.Unlock()
	if generation == 0 || frame.GetSessionGeneration() != generation {
		return protocolViolation("server frame generation mismatch")
	}

	session.opMu.Lock()
	defer session.opMu.Unlock()
	switch member := frame.GetFrame().(type) {
	case *externalproviderpb.ServerFrame_Open:
		if member == nil || member.Open == nil {
			return protocolViolation("server Open frame is missing")
		}
		return session.applyServerOpen(member.Open)
	case *externalproviderpb.ServerFrame_Data:
		if member == nil || member.Data == nil {
			return protocolViolation("server Data frame is missing")
		}
		return session.applyServerData(member.Data)
	case *externalproviderpb.ServerFrame_HalfClose:
		if member == nil || member.HalfClose == nil {
			return protocolViolation("server HalfClose frame is missing")
		}
		return session.applyServerHalfClose(member.HalfClose)
	case *externalproviderpb.ServerFrame_Reset_:
		if member == nil || member.Reset_ == nil {
			return protocolViolation("server Reset frame is missing")
		}
		return session.applyServerReset(member.Reset_)
	case *externalproviderpb.ServerFrame_Heartbeat:
		if member == nil || member.Heartbeat == nil {
			return protocolViolation("server Heartbeat frame is missing")
		}
		return session.applyServerHeartbeat(member.Heartbeat)
	case *externalproviderpb.ServerFrame_OpenAck:
		if member == nil || member.OpenAck == nil {
			return protocolViolation("server OpenAck frame is missing")
		}
		return session.applyServerOpenAck(member.OpenAck)
	case *externalproviderpb.ServerFrame_Ready:
		return protocolViolation("duplicate server Ready")
	default:
		return protocolViolation("server frame member is invalid")
	}
}

type executionChannelPhase uint8

const (
	executionChannelPending executionChannelPhase = iota + 1
	executionChannelAccepted
	executionChannelTerminal
)

type executionChannel struct {
	phase                       executionChannelPhase
	slotID                      string
	connection                  *executionConn
	cancel                      context.CancelCauseFunc
	localHalfClose              bool
	peerHalfClose               bool
	localReset                  bool
	peerResetSeen               bool
	peerDataAfterLocalResetSeen bool
	clientOpened                bool
	actorEgressKey              *ecdsa.PrivateKey
	actorEgressAck              chan actorEgressAckResult
	actorIdentity               ActorEgressIdentity
}

func (session *liveSession) applyServerOpen(open *externalproviderpb.OpenChannel) error {
	channelID := open.GetChannelId()
	if channelID == 0 || channelID%2 != 0 {
		return protocolViolation("server channel ID parity is invalid")
	}
	if _, advertised := session.config.slotSet[open.GetSlotId()]; !advertised {
		return protocolViolation("server Open references an unknown slot")
	}
	if open.GetActorEgress() != nil {
		return protocolViolation("server Open contains forbidden Actor egress credentials")
	}

	session.stateMu.Lock()
	if _, reused := session.channels[channelID]; reused {
		session.stateMu.Unlock()
		return protocolViolation("server channel ID was reused")
	}
	if len(session.channels) >= rememberedChannelLimit {
		session.stateMu.Unlock()
		return protocolViolation("remembered server channel limit is exhausted")
	}
	if session.activeChannels >= session.maxOpen {
		session.stateMu.Unlock()
		return protocolViolation("server exceeded max_open_channels")
	}

	var acceptor ExecutionAcceptor
	switch open.GetKind() {
	case externalproviderpb.ChannelKind_CHANNEL_KIND_ACTOR_INGRESS:
		ingress := session.config.ingressAcceptors[open.GetSlotId()]
		if ingress != nil {
			acceptor = ExecutionAcceptor(ingress)
		}
		if acceptor == nil {
			session.channels[channelID] = &executionChannel{phase: executionChannelTerminal, slotID: open.GetSlotId()}
			session.stateMu.Unlock()
			return session.sendFrame(session.ctx, session.clientFrame(&externalproviderpb.ClientFrame{Frame: &externalproviderpb.ClientFrame_OpenAck{OpenAck: &externalproviderpb.OpenChannelAck{
				ChannelId:    channelID,
				Accepted:     false,
				ErrorMessage: "actor ingress is not supported",
			}}}))
		}
	case externalproviderpb.ChannelKind_CHANNEL_KIND_EXECUTION_GRPC:
		acceptor = session.config.executionAcceptors[open.GetSlotId()]
	default:
		session.stateMu.Unlock()
		return protocolViolation("server Open channel kind is invalid")
	}
	if acceptor == nil {
		session.stateMu.Unlock()
		return protocolViolation("server Open has no channel acceptor")
	}
	// Accepted ingress and execution channels share identical bounded byte-
	// stream semantics from this point; their authority remains separated in
	// the maps above.
	connection := newExecutionConn(session, channelID, executionReceiveQueueDepth)
	callbackContext, cancelCallback := context.WithCancelCause(session.ctx)
	channel := &executionChannel{
		phase:      executionChannelPending,
		slotID:     open.GetSlotId(),
		connection: connection,
		cancel:     cancelCallback,
	}
	session.channels[channelID] = channel
	session.activeChannels++
	session.stateMu.Unlock()

	ack := session.clientFrame(&externalproviderpb.ClientFrame{Frame: &externalproviderpb.ClientFrame_OpenAck{OpenAck: &externalproviderpb.OpenChannelAck{
		ChannelId: channelID,
		Accepted:  true,
	}}})
	if err := session.sendFrame(session.ctx, ack); err != nil {
		return err
	}
	session.stateMu.Lock()
	if channel.phase != executionChannelPending {
		session.stateMu.Unlock()
		return protocolViolation("execution channel changed before OpenAck")
	}
	channel.phase = executionChannelAccepted
	session.stateMu.Unlock()
	session.acceptors.Add(1)
	go invokeExecutionAcceptor(callbackContext, acceptor, connection, &session.acceptors)
	return nil
}

func invokeExecutionAcceptor(ctx context.Context, acceptor ExecutionAcceptor, connection *executionConn, wait *sync.WaitGroup) {
	defer wait.Done()
	defer func() {
		_ = recover()
		_ = connection.Close()
	}()
	_ = acceptor(ctx, connection)
}

func (session *liveSession) applyServerData(data *externalproviderpb.ChannelData) error {
	if len(data.GetData()) == 0 {
		return protocolViolation("server Data is empty")
	}
	session.stateMu.Lock()
	if uint32(len(data.GetData())) > session.maxData {
		session.stateMu.Unlock()
		return protocolViolation("server Data exceeds max_data_bytes")
	}
	channel := session.channels[data.GetChannelId()]
	// Mirror the server's bounded protocol-v3 preview allowance for one Data
	// frame already in flight when the local Reset crossed the peer stream.
	if channel != nil && channel.phase == executionChannelTerminal && channel.localReset &&
		!channel.peerHalfClose && !channel.peerResetSeen {
		if channel.peerDataAfterLocalResetSeen {
			session.stateMu.Unlock()
			return protocolViolation("server repeated Data after local Reset")
		}
		channel.peerDataAfterLocalResetSeen = true
		session.stateMu.Unlock()
		return nil
	}
	channel, err := session.acceptedServerChannelLocked(data.GetChannelId())
	if err != nil {
		session.stateMu.Unlock()
		return err
	}
	if channel.peerHalfClose {
		session.stateMu.Unlock()
		return protocolViolation("server Data followed HalfClose")
	}
	connection := channel.connection
	if connection.enqueue(data.GetData()) {
		session.stateMu.Unlock()
		return nil
	}
	channel.localReset = true
	session.terminalizeLocked(channel, ErrExecutionBackpressure)
	session.stateMu.Unlock()
	connection.fail(ErrExecutionBackpressure)
	return session.sendFrame(session.ctx, session.clientFrame(&externalproviderpb.ClientFrame{Frame: &externalproviderpb.ClientFrame_Reset_{Reset_: &externalproviderpb.ResetChannel{
		ChannelId: data.GetChannelId(),
		GrpcCode:  uint32(codes.ResourceExhausted),
		Reason:    "client receive queue exhausted",
	}}}))
}

func (session *liveSession) applyServerHalfClose(halfClose *externalproviderpb.HalfCloseChannel) error {
	session.stateMu.Lock()
	channel := session.channels[halfClose.GetChannelId()]
	if channel != nil && channel.phase == executionChannelTerminal && channel.localReset {
		if channel.peerHalfClose {
			session.stateMu.Unlock()
			return protocolViolation("server repeated crossed HalfClose")
		}
		channel.peerHalfClose = true
		session.stateMu.Unlock()
		return nil
	}
	channel, err := session.acceptedServerChannelLocked(halfClose.GetChannelId())
	if err != nil {
		session.stateMu.Unlock()
		return err
	}
	if channel.peerHalfClose {
		session.stateMu.Unlock()
		return protocolViolation("server repeated HalfClose")
	}
	channel.peerHalfClose = true
	connection := channel.connection
	if channel.localHalfClose {
		session.terminalizeLocked(channel, net.ErrClosed)
	}
	session.stateMu.Unlock()
	connection.peerClosed()
	return nil
}

func (session *liveSession) applyServerReset(reset *externalproviderpb.ResetChannel) error {
	if reset.GetGrpcCode() == 0 || reset.GetGrpcCode() > uint32(codes.Unauthenticated) ||
		!utf8.ValidString(reset.GetReason()) || len(reset.GetReason()) > maximumChannelTextBytes {
		return protocolViolation("server Reset is invalid")
	}
	session.stateMu.Lock()
	channel := session.channels[reset.GetChannelId()]
	if channel != nil && channel.phase == executionChannelTerminal &&
		(channel.localReset || (channel.localHalfClose && channel.peerHalfClose)) {
		if channel.peerResetSeen {
			session.stateMu.Unlock()
			return protocolViolation("server repeated crossed Reset")
		}
		channel.peerResetSeen = true
		session.stateMu.Unlock()
		return nil
	}
	channel, err := session.acceptedServerChannelLocked(reset.GetChannelId())
	if err != nil {
		session.stateMu.Unlock()
		return err
	}
	connection := channel.connection
	channel.peerResetSeen = true
	session.terminalizeLocked(channel, ErrExecutionReset)
	session.stateMu.Unlock()
	connection.fail(ErrExecutionReset)
	return nil
}

func (session *liveSession) applyServerHeartbeat(heartbeat *externalproviderpb.Heartbeat) error {
	if heartbeat.GetNonce() == 0 || heartbeat.GetAcknowledgement() {
		return protocolViolation("server Heartbeat is invalid or unsolicited")
	}
	return session.sendFrame(session.ctx, session.clientFrame(&externalproviderpb.ClientFrame{Frame: &externalproviderpb.ClientFrame_Heartbeat{Heartbeat: &externalproviderpb.Heartbeat{
		Nonce:           heartbeat.GetNonce(),
		Acknowledgement: true,
	}}}))
}

func (session *liveSession) acceptedServerChannelLocked(channelID uint64) (*executionChannel, error) {
	if channelID == 0 {
		return nil, protocolViolation("server frame channel ID is invalid")
	}
	channel := session.channels[channelID]
	if channel == nil || channel.phase != executionChannelAccepted || channel.connection == nil {
		return nil, protocolViolation("server frame references a channel in an invalid phase")
	}
	return channel, nil
}

func (session *liveSession) terminalizeLocked(channel *executionChannel, cause error) {
	if channel.phase != executionChannelTerminal {
		channel.phase = executionChannelTerminal
		if session.activeChannels > 0 {
			session.activeChannels--
		}
		if channel.cancel != nil {
			channel.cancel(cause)
			channel.cancel = nil
		}
	}
}

func (session *liveSession) clientFrame(frame *externalproviderpb.ClientFrame) *externalproviderpb.ClientFrame {
	frame.SessionGeneration = session.generationValue()
	return frame
}

func (session *liveSession) generationValue() uint64 {
	session.stateMu.Lock()
	defer session.stateMu.Unlock()
	return session.generation
}

func (session *liveSession) runSender() {
	defer close(session.senderDone)
	for {
		select {
		case <-session.ctx.Done():
			return
		case request := <-session.sendQueue:
			if request.ctx == nil || request.ctx.Err() != nil {
				sendResult(request.result, requestContextError(request.ctx))
				continue
			}
			if session.ctx.Err() != nil {
				sendResult(request.result, ErrSessionClosed)
				return
			}
			err := session.stream.Send(request.frame)
			if err != nil {
				err = sanitizedConnectError(err)
			}
			sendResult(request.result, err)
			if err != nil {
				session.cancel(err)
				return
			}
		}
	}
}

func sendResult(result chan error, err error) {
	select {
	case result <- err:
	default:
	}
}

func (session *liveSession) sendFrame(ctx context.Context, frame *externalproviderpb.ClientFrame) error {
	if ctx == nil || frame == nil || proto.Size(frame) > maximumWireMessageBytes {
		return fmt.Errorf("managed Substrate client frame is invalid")
	}
	if err := ctx.Err(); err != nil {
		return requestContextError(ctx)
	}
	if session.ctx.Err() != nil {
		return ErrSessionClosed
	}
	request := clientSendRequest{
		ctx:    ctx,
		frame:  proto.Clone(frame).(*externalproviderpb.ClientFrame),
		result: make(chan error, 1),
	}
	select {
	case <-ctx.Done():
		return requestContextError(ctx)
	case <-session.ctx.Done():
		return ErrSessionClosed
	case session.sendQueue <- request:
	}
	select {
	case err := <-request.result:
		return err
	case <-ctx.Done():
		// Once queued, cancellation makes the outcome ambiguous. End the whole
		// generation so no later frame can overtake this transition.
		err := requestContextError(ctx)
		session.cancel(err)
		return err
	case <-session.ctx.Done():
		select {
		case err := <-request.result:
			return err
		default:
			return ErrSessionClosed
		}
	}
}

func requestContextError(ctx context.Context) error {
	if ctx == nil {
		return ErrSessionClosed
	}
	cause := context.Cause(ctx)
	if errors.Is(cause, os.ErrDeadlineExceeded) {
		return os.ErrDeadlineExceeded
	}
	if errors.Is(cause, ErrExecutionReset) || errors.Is(cause, ErrExecutionBackpressure) || errors.Is(cause, net.ErrClosed) {
		return cause
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrSessionClosed
}

func (session *liveSession) receiveError(err error) error {
	if session.ctx.Err() != nil {
		if errors.Is(session.ctx.Err(), context.DeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return context.Canceled
	}
	if errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: managed Substrate Connect stream ended", ErrSessionTransient)
	}
	return sanitizedConnectError(err)
}

func sanitizedConnectError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	code := status.Code(err)
	sanitized := fmt.Errorf("managed Substrate Connect failed with gRPC status %s", code)
	switch code {
	case codes.Aborted:
		return fmt.Errorf("%w: %v", ErrSessionReplaced, sanitized)
	case codes.Unknown, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Internal, codes.Unavailable, codes.Unauthenticated:
		return fmt.Errorf("%w: %v", ErrSessionTransient, sanitized)
	default:
		return sanitized
	}
}

func protocolViolation(detail string) error {
	return fmt.Errorf("%w: %s", ErrSessionProtocol, detail)
}

func (session *liveSession) shutdown() {
	session.closeOnce.Do(func() {
		session.cancel(ErrSessionClosed)
		session.opMu.Lock()
		session.stateMu.Lock()
		connections := make([]*executionConn, 0, session.activeChannels)
		for _, channel := range session.channels {
			if channel.connection != nil && channel.phase != executionChannelTerminal {
				channel.phase = executionChannelTerminal
				if channel.cancel != nil {
					channel.cancel(ErrSessionClosed)
					channel.cancel = nil
				}
				connections = append(connections, channel.connection)
			}
		}
		session.activeChannels = 0
		session.stateMu.Unlock()
		for _, connection := range connections {
			connection.fail(ErrSessionClosed)
		}
		session.opMu.Unlock()
		session.acceptors.Wait()
		<-session.senderDone
		_ = session.stream.CloseSend()
	})
}

func (session *liveSession) sendData(ctx context.Context, connection *executionConn, data []byte) error {
	session.opMu.Lock()
	defer session.opMu.Unlock()
	if err := ctx.Err(); err != nil {
		return requestContextError(ctx)
	}
	session.stateMu.Lock()
	channel := session.channels[connection.channelID]
	if channel == nil || channel.connection != connection || channel.phase != executionChannelAccepted || channel.localHalfClose {
		session.stateMu.Unlock()
		return net.ErrClosed
	}
	session.stateMu.Unlock()
	return session.sendFrame(ctx, session.clientFrame(&externalproviderpb.ClientFrame{Frame: &externalproviderpb.ClientFrame_Data{Data: &externalproviderpb.ChannelData{
		ChannelId: connection.channelID,
		Data:      slices.Clone(data),
	}}}))
}

func (session *liveSession) halfClose(ctx context.Context, connection *executionConn) error {
	session.opMu.Lock()
	defer session.opMu.Unlock()
	session.stateMu.Lock()
	channel := session.channels[connection.channelID]
	if channel == nil || channel.connection != connection || channel.phase != executionChannelAccepted || channel.localHalfClose {
		session.stateMu.Unlock()
		return net.ErrClosed
	}
	session.stateMu.Unlock()
	if err := session.sendFrame(ctx, session.clientFrame(&externalproviderpb.ClientFrame{Frame: &externalproviderpb.ClientFrame_HalfClose{HalfClose: &externalproviderpb.HalfCloseChannel{
		ChannelId: connection.channelID,
	}}})); err != nil {
		return err
	}
	session.stateMu.Lock()
	channel = session.channels[connection.channelID]
	if channel == nil || channel.connection != connection || channel.phase != executionChannelAccepted {
		session.stateMu.Unlock()
		return net.ErrClosed
	}
	channel.localHalfClose = true
	if channel.peerHalfClose {
		session.terminalizeLocked(channel, net.ErrClosed)
	}
	session.stateMu.Unlock()
	connection.localClosed()
	return nil
}

func (session *liveSession) reset(ctx context.Context, connection *executionConn) error {
	session.opMu.Lock()
	defer session.opMu.Unlock()
	session.stateMu.Lock()
	channel := session.channels[connection.channelID]
	if channel == nil || channel.connection != connection || channel.phase == executionChannelTerminal {
		session.stateMu.Unlock()
		connection.fail(net.ErrClosed)
		return nil
	}
	if channel.phase != executionChannelAccepted {
		session.stateMu.Unlock()
		connection.fail(net.ErrClosed)
		return net.ErrClosed
	}
	channel.localReset = true
	session.terminalizeLocked(channel, net.ErrClosed)
	session.stateMu.Unlock()
	connection.fail(net.ErrClosed)
	if session.ctx.Err() != nil {
		return ErrSessionClosed
	}
	return session.sendFrame(ctx, session.clientFrame(&externalproviderpb.ClientFrame{Frame: &externalproviderpb.ClientFrame_Reset_{Reset_: &externalproviderpb.ResetChannel{
		ChannelId: connection.channelID,
		GrpcCode:  uint32(codes.Canceled),
		Reason:    "client closed execution channel",
	}}}))
}

type executionConn struct {
	session   *liveSession
	channelID uint64
	limit     uint32

	stateMu        sync.Mutex
	chunks         [][]byte
	readBuffer     []byte
	peerReadDone   bool
	localWriteDone bool
	terminalErr    error
	readDeadline   time.Time
	writeDeadline  time.Time
	writeOperation uint64
	writeCancel    context.CancelCauseFunc
	writeTimer     *time.Timer
	writeTimerGen  uint64
	notify         chan struct{}

	readMu  sync.Mutex
	writeMu sync.Mutex
	close   sync.Once
}

func newExecutionConn(session *liveSession, channelID uint64, limit uint32) *executionConn {
	return &executionConn{
		session:   session,
		channelID: channelID,
		limit:     limit,
		notify:    make(chan struct{}, 1),
	}
}

func (connection *executionConn) signal() {
	select {
	case connection.notify <- struct{}{}:
	default:
	}
}

func (connection *executionConn) enqueue(data []byte) bool {
	connection.stateMu.Lock()
	defer connection.stateMu.Unlock()
	if connection.terminalErr != nil || connection.peerReadDone || uint32(len(connection.chunks)) >= connection.limit {
		return false
	}
	connection.chunks = append(connection.chunks, slices.Clone(data))
	connection.signal()
	return true
}

func (connection *executionConn) peerClosed() {
	connection.stateMu.Lock()
	connection.peerReadDone = true
	connection.stateMu.Unlock()
	connection.signal()
}

func (connection *executionConn) localClosed() {
	connection.stateMu.Lock()
	connection.localWriteDone = true
	connection.stateMu.Unlock()
}

func (connection *executionConn) fail(err error) {
	if err == nil {
		err = ErrSessionClosed
	}
	connection.stateMu.Lock()
	writeCancel := connection.writeCancel
	if connection.terminalErr == nil {
		connection.terminalErr = err
		connection.chunks = nil
		connection.readBuffer = nil
	}
	connection.stateMu.Unlock()
	if writeCancel != nil {
		writeCancel(err)
	}
	connection.signal()
}

func (connection *executionConn) interruptWrite(err error) {
	connection.stateMu.Lock()
	writeCancel := connection.writeCancel
	connection.stateMu.Unlock()
	if writeCancel != nil {
		writeCancel(err)
	}
}

func (connection *executionConn) Read(destination []byte) (int, error) {
	if len(destination) == 0 {
		return 0, nil
	}
	connection.readMu.Lock()
	defer connection.readMu.Unlock()
	for {
		connection.stateMu.Lock()
		if connection.terminalErr != nil {
			err := connection.terminalErr
			connection.stateMu.Unlock()
			return 0, err
		}
		if len(connection.readBuffer) == 0 && len(connection.chunks) > 0 {
			connection.readBuffer = connection.chunks[0]
			connection.chunks = connection.chunks[1:]
		}
		if len(connection.readBuffer) > 0 {
			count := copy(destination, connection.readBuffer)
			connection.readBuffer = connection.readBuffer[count:]
			connection.stateMu.Unlock()
			return count, nil
		}
		if connection.peerReadDone {
			connection.stateMu.Unlock()
			return 0, io.EOF
		}
		deadline := connection.readDeadline
		connection.stateMu.Unlock()
		if err := connection.waitForNotification(deadline); err != nil {
			return 0, err
		}
	}
}

func (connection *executionConn) waitForNotification(deadline time.Time) error {
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return os.ErrDeadlineExceeded
	}
	var timer *time.Timer
	var timeout <-chan time.Time
	if !deadline.IsZero() {
		timer = time.NewTimer(time.Until(deadline))
		timeout = timer.C
		defer timer.Stop()
	}
	select {
	case <-connection.notify:
		return nil
	case <-connection.session.ctx.Done():
		return ErrSessionClosed
	case <-timeout:
		return os.ErrDeadlineExceeded
	}
}

func (connection *executionConn) Write(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	connection.writeMu.Lock()
	defer connection.writeMu.Unlock()
	connection.session.stateMu.Lock()
	maxData := int(connection.session.maxData)
	connection.session.stateMu.Unlock()
	if maxData <= 0 {
		return 0, ErrSessionClosed
	}
	written := 0
	for written < len(data) {
		end := min(written+maxData, len(data))
		ctx, cleanup, err := connection.writeContext()
		if err != nil {
			return written, err
		}
		err = connection.session.sendData(ctx, connection, data[written:end])
		cleanup()
		if err != nil {
			return written, err
		}
		written = end
	}
	return written, nil
}

func (connection *executionConn) writeContext() (context.Context, func(), error) {
	connection.stateMu.Lock()
	if connection.localWriteDone || connection.terminalErr != nil {
		err := connection.terminalErr
		if err == nil {
			err = net.ErrClosed
		}
		connection.stateMu.Unlock()
		return nil, func() {}, err
	}
	if !connection.writeDeadline.IsZero() && !time.Now().Before(connection.writeDeadline) {
		connection.stateMu.Unlock()
		return nil, func() {}, os.ErrDeadlineExceeded
	}
	ctx, cancel := context.WithCancelCause(connection.session.ctx)
	connection.writeOperation++
	operation := connection.writeOperation
	connection.writeCancel = cancel
	connection.installWriteTimerLocked(cancel)
	connection.stateMu.Unlock()
	cleanup := func() {
		connection.stateMu.Lock()
		if connection.writeOperation == operation {
			connection.stopWriteTimerLocked()
			connection.writeCancel = nil
		}
		connection.stateMu.Unlock()
		cancel(context.Canceled)
	}
	return ctx, cleanup, nil
}

func (connection *executionConn) installWriteTimerLocked(cancel context.CancelCauseFunc) {
	connection.stopWriteTimerLocked()
	if connection.writeDeadline.IsZero() || cancel == nil {
		return
	}
	remaining := time.Until(connection.writeDeadline)
	if remaining <= 0 {
		cancel(os.ErrDeadlineExceeded)
		return
	}
	connection.writeTimerGen++
	generation := connection.writeTimerGen
	operation := connection.writeOperation
	connection.writeTimer = time.AfterFunc(remaining, func() {
		connection.expireWriteDeadline(operation, generation, cancel)
	})
}

func (connection *executionConn) stopWriteTimerLocked() {
	connection.writeTimerGen++
	if connection.writeTimer != nil {
		connection.writeTimer.Stop()
		connection.writeTimer = nil
	}
}

func (connection *executionConn) expireWriteDeadline(operation, generation uint64, cancel context.CancelCauseFunc) {
	connection.stateMu.Lock()
	if connection.writeOperation != operation || connection.writeTimerGen != generation || connection.writeCancel == nil {
		connection.stateMu.Unlock()
		return
	}
	connection.writeTimer = nil
	connection.writeTimerGen++
	cancel(os.ErrDeadlineExceeded)
	connection.stateMu.Unlock()
}

// CloseWrite implements the half-close interface used by gRPC transports.
func (connection *executionConn) CloseWrite() error {
	connection.writeMu.Lock()
	defer connection.writeMu.Unlock()
	ctx, cleanup, err := connection.writeContext()
	if err != nil {
		return err
	}
	defer cleanup()
	return connection.session.halfClose(ctx, connection)
}

func (connection *executionConn) Close() error {
	var closeErr error
	connection.close.Do(func() {
		connection.interruptWrite(net.ErrClosed)
		ctx, cancel := context.WithTimeout(connection.session.ctx, executionCloseTimeout)
		closeErr = connection.session.reset(ctx, connection)
		cancel()
	})
	return closeErr
}

func (connection *executionConn) LocalAddr() net.Addr  { return executionAddress("client-local") }
func (connection *executionConn) RemoteAddr() net.Addr { return executionAddress("substrate") }

func (connection *executionConn) SetDeadline(deadline time.Time) error {
	connection.stateMu.Lock()
	connection.readDeadline = deadline
	connection.writeDeadline = deadline
	connection.installWriteTimerLocked(connection.writeCancel)
	connection.stateMu.Unlock()
	connection.signal()
	return nil
}

func (connection *executionConn) SetReadDeadline(deadline time.Time) error {
	connection.stateMu.Lock()
	connection.readDeadline = deadline
	connection.stateMu.Unlock()
	connection.signal()
	return nil
}

func (connection *executionConn) SetWriteDeadline(deadline time.Time) error {
	connection.stateMu.Lock()
	connection.writeDeadline = deadline
	connection.installWriteTimerLocked(connection.writeCancel)
	connection.stateMu.Unlock()
	return nil
}

type executionAddress string

func (executionAddress) Network() string        { return "external-execution" }
func (address executionAddress) String() string { return string(address) }

func zeroBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

var _ net.Conn = (*executionConn)(nil)
