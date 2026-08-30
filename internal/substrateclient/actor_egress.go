package substrateclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agent-substrate/substrate/pkg/proto/externalproviderpb"
	"github.com/google/uuid"
)

const (
	maximumActorEgressCSRBytes       = 16 << 10
	maximumActorEgressChainBytes     = 256 << 10
	maximumActorEgressChainLength    = 8
	maximumActorEgressTrustBytes     = 256 << 10
	maximumActorEgressCertificateTTL = 5 * time.Minute
	actorEgressClockSkew             = 30 * time.Second
)

var (
	actorIdentityOID        = []int{1, 3, 6, 1, 4, 1, 11129, 2, 12, 2}
	externalRouteBindingOID = []int{1, 3, 6, 1, 4, 1, 11129, 2, 12, 3}
)

type actorEgressAckResult struct {
	tlsConfig *tls.Config
	err       error
}

type actorIdentityClaim struct {
	Atespace  string
	ActorName string
	ActorUid  string
	Purpose   string
}

type externalRouteBindingClaim struct {
	Version           uint32
	RegistrationUID   string
	SlotID            string
	WorkerUID         string
	SessionGeneration uint64
	ExecutionIdentity string
}

// DialActorEgress opens a protocol-v3 client channel, authenticates it with a
// one-channel in-memory key, and then performs one CONNECT through the fixed
// cluster gateway. Only destination reaches CONNECT; OpenChannel carries no
// gateway, route, Actor, Worker, or destination authority.
func (session *liveSession) DialActorEgress(ctx context.Context, slotID string, identity ActorEgressIdentity, destination string) (net.Conn, error) {
	if session == nil || ctx == nil || !validExternalIdentity(slotID) ||
		!validExternalIdentity(identity.Atespace) || !validExternalIdentity(identity.Name) {
		return nil, ErrActorEgressUnavailable
	}
	actorUID, actorUIDErr := uuid.Parse(identity.UID)
	if actorUIDErr != nil || actorUID.String() != identity.UID {
		return nil, ErrActorEgressUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	canonicalDestination, err := canonicalActorEgressDestination(destination)
	if err != nil {
		return nil, ErrActorEgressUnavailable
	}
	raw, tlsConfig, err := session.openActorEgressChannel(ctx, slotID, identity)
	if err != nil {
		return nil, err
	}
	tlsConnection := tls.Client(raw, tlsConfig)
	if err := tlsConnection.HandshakeContext(ctx); err != nil {
		_ = tlsConnection.Close()
		if contextErr := ctx.Err(); contextErr != nil {
			return nil, contextErr
		}
		return nil, ErrActorEgressUnavailable
	}

	request := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Host: canonicalDestination},
		Host:   canonicalDestination,
	}
	if err := request.Write(tlsConnection); err != nil {
		_ = tlsConnection.Close()
		if contextErr := ctx.Err(); contextErr != nil {
			return nil, contextErr
		}
		return nil, ErrActorEgressUnavailable
	}
	reader := bufio.NewReaderSize(tlsConnection, 16<<10)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		_ = tlsConnection.Close()
		if contextErr := ctx.Err(); contextErr != nil {
			return nil, contextErr
		}
		return nil, ErrActorEgressUnavailable
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
		_ = response.Body.Close()
		_ = tlsConnection.Close()
		return nil, ErrActorEgressUnavailable
	}
	return &actorEgressBufferedConn{Conn: tlsConnection, reader: reader}, nil
}

func (session *liveSession) openActorEgressChannel(ctx context.Context, slotID string, identity ActorEgressIdentity) (*executionConn, *tls.Config, error) {
	if _, ok := session.config.slotSet[slotID]; !ok {
		return nil, nil, ErrActorEgressUnavailable
	}
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	if err != nil {
		return nil, nil, ErrActorEgressUnavailable
	}
	csr, err := x509.CreateCertificateRequest(cryptorand.Reader, &x509.CertificateRequest{}, privateKey)
	if err != nil || len(csr) == 0 || len(csr) > maximumActorEgressCSRBytes {
		return nil, nil, ErrActorEgressUnavailable
	}

	session.opMu.Lock()
	if err := ctx.Err(); err != nil {
		session.opMu.Unlock()
		return nil, nil, err
	}
	session.stateMu.Lock()
	if session.ctx.Err() != nil || session.generation == 0 || session.nextClientID == 0 ||
		len(session.channels) >= rememberedChannelLimit || session.activeChannels >= session.maxOpen {
		session.stateMu.Unlock()
		session.opMu.Unlock()
		return nil, nil, ErrActorEgressUnavailable
	}
	channelID := session.nextClientID
	if channelID > ^uint64(0)-2 {
		session.nextClientID = 0
	} else {
		session.nextClientID += 2
	}
	connection := newExecutionConn(session, channelID, executionReceiveQueueDepth)
	ack := make(chan actorEgressAckResult, 1)
	channel := &executionChannel{
		phase:          executionChannelPending,
		slotID:         slotID,
		connection:     connection,
		clientOpened:   true,
		actorEgressKey: privateKey,
		actorEgressAck: ack,
		actorIdentity:  identity,
	}
	session.channels[channelID] = channel
	session.activeChannels++
	session.stateMu.Unlock()

	open := session.clientFrame(&externalproviderpb.ClientFrame{Frame: &externalproviderpb.ClientFrame_Open{Open: &externalproviderpb.OpenChannel{
		ChannelId: channelID,
		Kind:      externalproviderpb.ChannelKind_CHANNEL_KIND_ACTOR_EGRESS,
		SlotId:    slotID,
		ActorEgress: &externalproviderpb.ActorEgressOpen{
			CertificateSigningRequestDer: csr,
		},
	}}})
	err = session.sendFrame(ctx, open)
	if err != nil {
		session.stateMu.Lock()
		if channel.phase != executionChannelTerminal {
			session.terminalizeLocked(channel, ErrActorEgressUnavailable)
		}
		channel.actorEgressKey = nil
		session.stateMu.Unlock()
		connection.fail(ErrActorEgressUnavailable)
	}
	session.opMu.Unlock()
	if err != nil {
		return nil, nil, err
	}

	select {
	case result := <-ack:
		if result.err != nil || result.tlsConfig == nil {
			return nil, nil, result.err
		}
		return connection, result.tlsConfig, nil
	case <-ctx.Done():
		// A pending Open cannot be retracted without ambiguity. Fence this whole
		// generation so a later Ack cannot grant a tunnel to a canceled caller.
		session.cancel(ctx.Err())
		return nil, nil, ctx.Err()
	case <-session.ctx.Done():
		return nil, nil, ErrSessionClosed
	}
}

func (session *liveSession) applyServerOpenAck(ack *externalproviderpb.OpenChannelAck) error {
	if ack == nil || len(ack.ProtoReflect().GetUnknown()) != 0 {
		return protocolViolation("server OpenAck contains unsupported fields")
	}
	channelID := ack.GetChannelId()
	if channelID == 0 || channelID%2 == 0 {
		return protocolViolation("server OpenAck channel ID parity is invalid")
	}
	if !utf8.ValidString(ack.GetErrorMessage()) || len(ack.GetErrorMessage()) > maximumChannelTextBytes {
		return protocolViolation("server OpenAck error text is invalid")
	}

	session.stateMu.Lock()
	channel := session.channels[channelID]
	if channel == nil || !channel.clientOpened || channel.phase != executionChannelPending ||
		channel.connection == nil || channel.actorEgressKey == nil || channel.actorEgressAck == nil {
		session.stateMu.Unlock()
		return protocolViolation("server OpenAck references a channel in an invalid phase")
	}
	privateKey := channel.actorEgressKey
	session.stateMu.Unlock()

	if !ack.GetAccepted() {
		if ack.GetErrorMessage() == "" || ack.GetActorEgress() != nil {
			return protocolViolation("server rejected OpenAck is malformed")
		}
		session.stateMu.Lock()
		if channel.phase != executionChannelPending || channel.actorEgressKey != privateKey {
			session.stateMu.Unlock()
			return protocolViolation("server OpenAck raced a channel transition")
		}
		channel.actorEgressKey = nil
		session.terminalizeLocked(channel, ErrActorEgressRejected)
		connection := channel.connection
		result := channel.actorEgressAck
		session.stateMu.Unlock()
		connection.fail(ErrActorEgressRejected)
		result <- actorEgressAckResult{err: ErrActorEgressRejected}
		return nil
	}
	if ack.GetErrorMessage() != "" || ack.GetActorEgress() == nil {
		return protocolViolation("server accepted OpenAck is malformed")
	}
	tlsConfig, err := actorEgressTLSConfig(
		ack.GetActorEgress(), privateKey, session.config.registrationUID, channel.slotID, session.generationValue(), channel.actorIdentity,
	)
	if err != nil {
		return protocolViolation("server Actor egress credentials are invalid")
	}

	session.stateMu.Lock()
	if channel.phase != executionChannelPending || channel.actorEgressKey != privateKey {
		session.stateMu.Unlock()
		return protocolViolation("server OpenAck raced a channel transition")
	}
	channel.actorEgressKey = nil
	channel.phase = executionChannelAccepted
	result := channel.actorEgressAck
	session.stateMu.Unlock()
	result <- actorEgressAckResult{tlsConfig: tlsConfig}
	return nil
}

func actorEgressTLSConfig(
	credential *externalproviderpb.ActorEgressOpenAck,
	privateKey *ecdsa.PrivateKey,
	registrationUID, slotID string,
	generation uint64,
	expectedActor ActorEgressIdentity,
) (*tls.Config, error) {
	if credential == nil || privateKey == nil || len(credential.ProtoReflect().GetUnknown()) != 0 ||
		generation == 0 || !validExternalIdentity(registrationUID) || !validExternalIdentity(slotID) {
		return nil, ErrActorEgressUnavailable
	}
	chainDER := credential.GetCertificateChainDer()
	if len(chainDER) == 0 || len(chainDER) > maximumActorEgressChainLength {
		return nil, ErrActorEgressUnavailable
	}
	chain := make([]*x509.Certificate, len(chainDER))
	total := 0
	for index, der := range chainDER {
		if len(der) == 0 || total > maximumActorEgressChainBytes-len(der) {
			return nil, ErrActorEgressUnavailable
		}
		total += len(der)
		certificate, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, ErrActorEgressUnavailable
		}
		chain[index] = certificate
	}
	leaf := chain[0]
	publicKey, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || publicKey.Curve != elliptic.P256() || !publicKey.Equal(&privateKey.PublicKey) ||
		leaf.IsCA || leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 ||
		!slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		return nil, ErrActorEgressUnavailable
	}
	now := time.Now()
	if leaf.NotBefore.After(now.Add(actorEgressClockSkew)) || !leaf.NotAfter.After(now) ||
		leaf.NotAfter.Sub(leaf.NotBefore) > maximumActorEgressCertificateTTL {
		return nil, ErrActorEgressUnavailable
	}
	for index := 0; index+1 < len(chain); index++ {
		if !chain[index+1].IsCA || chain[index].CheckSignatureFrom(chain[index+1]) != nil {
			return nil, ErrActorEgressUnavailable
		}
	}
	if err := validateActorEgressClaims(leaf, registrationUID, slotID, generation, expectedActor); err != nil {
		return nil, err
	}

	serverName := credential.GetGatewayServerName()
	if !validGatewayServerName(serverName) {
		return nil, ErrActorEgressUnavailable
	}
	roots, err := parseActorEgressTrustBundle(credential.GetGatewayTrustBundlePem())
	if err != nil {
		return nil, err
	}
	certificateChain := make([][]byte, len(chainDER))
	for index := range chainDER {
		certificateChain[index] = slices.Clone(chainDER[index])
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    roots,
		ServerName: serverName,
		Certificates: []tls.Certificate{{
			Certificate: certificateChain,
			PrivateKey:  privateKey,
			Leaf:        leaf,
		}},
	}, nil
}

func validateActorEgressClaims(leaf *x509.Certificate, registrationUID, slotID string, generation uint64, expectedActor ActorEgressIdentity) error {
	actorRaw, actorCount := certificateExtension(leaf, actorIdentityOID)
	routeRaw, routeCount := certificateExtension(leaf, externalRouteBindingOID)
	if actorCount != 1 || routeCount != 1 {
		return ErrActorEgressUnavailable
	}
	var actor actorIdentityClaim
	if decodeStrictJSON(actorRaw, &actor) != nil || actor.Atespace != expectedActor.Atespace ||
		actor.ActorName != expectedActor.Name || actor.ActorUid != expectedActor.UID || actor.Purpose != "atunnel" {
		return ErrActorEgressUnavailable
	}
	actorUID, err := uuid.Parse(actor.ActorUid)
	if err != nil || actorUID.String() != actor.ActorUid {
		return ErrActorEgressUnavailable
	}
	var route externalRouteBindingClaim
	if decodeStrictJSON(routeRaw, &route) != nil || route.Version != 1 ||
		route.RegistrationUID != registrationUID || route.SlotID != slotID ||
		route.SessionGeneration != generation || !validExternalIdentity(route.ExecutionIdentity) {
		return ErrActorEgressUnavailable
	}
	workerUID, err := uuid.Parse(route.WorkerUID)
	if err != nil || workerUID.String() != route.WorkerUID {
		return ErrActorEgressUnavailable
	}
	return nil
}

func certificateExtension(certificate *x509.Certificate, oid []int) ([]byte, int) {
	if certificate == nil {
		return nil, 0
	}
	var value []byte
	count := 0
	for _, extension := range certificate.Extensions {
		if slices.Equal([]int(extension.Id), oid) {
			count++
			value = extension.Value
		}
	}
	return value, count
}

func decodeStrictJSON(raw []byte, destination any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("trailing JSON")
	}
	return nil
}

func parseActorEgressTrustBundle(raw []byte) (*x509.CertPool, error) {
	if len(raw) == 0 || len(raw) > maximumActorEgressTrustBytes {
		return nil, ErrActorEgressUnavailable
	}
	pool := x509.NewCertPool()
	rest := bytes.TrimSpace(raw)
	count := 0
	for len(rest) > 0 {
		block, remaining := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			return nil, ErrActorEgressUnavailable
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !certificate.IsCA {
			return nil, ErrActorEgressUnavailable
		}
		pool.AddCert(certificate)
		count++
		if count > maximumActorEgressChainLength {
			return nil, ErrActorEgressUnavailable
		}
		rest = bytes.TrimSpace(remaining)
	}
	if count == 0 {
		return nil, ErrActorEgressUnavailable
	}
	return pool, nil
}

func validGatewayServerName(value string) bool {
	if len(value) == 0 || len(value) > 253 || strings.TrimSpace(value) != value ||
		strings.HasSuffix(value, ".") || net.ParseIP(value) != nil {
		return false
	}
	labels := strings.Split(value, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, character := range label {
			if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') &&
				(character < '0' || character > '9') && character != '-' {
				return false
			}
		}
	}
	return true
}

func canonicalActorEgressDestination(destination string) (string, error) {
	host, port, err := net.SplitHostPort(destination)
	if err != nil || host == "" || strings.TrimSpace(destination) != destination {
		return "", ErrActorEgressUnavailable
	}
	parsedPort, err := strconv.ParseUint(port, 10, 16)
	if err != nil || parsedPort == 0 {
		return "", ErrActorEgressUnavailable
	}
	canonicalPort := strconv.FormatUint(parsedPort, 10)
	if parsed := net.ParseIP(host); parsed != nil {
		return net.JoinHostPort(parsed.String(), canonicalPort), nil
	}
	canonicalHost := strings.ToLower(host)
	if !validGatewayServerName(canonicalHost) {
		return "", ErrActorEgressUnavailable
	}
	return net.JoinHostPort(canonicalHost, canonicalPort), nil
}

type actorEgressBufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (connection *actorEgressBufferedConn) Read(destination []byte) (int, error) {
	return connection.reader.Read(destination)
}

func (connection *actorEgressBufferedConn) CloseWrite() error {
	if writer, ok := connection.Conn.(interface{ CloseWrite() error }); ok {
		return writer.CloseWrite()
	}
	return nil
}

var _ ActorEgressDialer = (*liveSession)(nil)
var _ net.Conn = (*actorEgressBufferedConn)(nil)
