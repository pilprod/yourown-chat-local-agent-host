package substrateclient

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/agent-substrate/substrate/pkg/proto/externalproviderpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const (
	testActorUID  = "00000000-0000-4000-8000-000000000021"
	testWorkerUID = "00000000-0000-4000-8000-000000000022"
)

var testActorEgressIdentity = ActorEgressIdentity{Atespace: "tenant-a", Name: "actor-a", UID: testActorUID}

func TestActorEgressTLSConfigVerifiesExactIdentityKeyTrustAndSNI(t *testing.T) {
	actorKey := testECDSAKey(t)
	gatewayCA, gatewayCAKey := testCA(t, "gateway-root")
	credential := testActorEgressCredential(t, &actorKey.PublicKey, gatewayCA)
	config, err := actorEgressTLSConfig(credential, actorKey, testRegistration, "slot-a", 9, testActorEgressIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if config.ServerName != "gateway.test" || config.RootCAs == nil || len(config.Certificates) != 1 {
		t.Fatalf("TLS config omitted fixed SNI, roots, or client chain")
	}

	serverCertificate := testServerCertificate(t, gatewayCA, gatewayCAKey, "gateway.test")
	clientRaw, serverRaw := net.Pipe()
	defer clientRaw.Close()
	defer serverRaw.Close()
	seenSNI := make(chan string, 1)
	server := tls.Server(serverRaw, &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{serverCertificate},
		ClientAuth:   tls.RequireAnyClientCert,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			seenSNI <- hello.ServerName
			return nil, nil
		},
	})
	serverResult := make(chan error, 1)
	go func() { serverResult <- server.Handshake() }()
	client := tls.Client(clientRaw, config)
	if err := client.Handshake(); err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	if err := <-serverResult; err != nil {
		t.Fatalf("server handshake: %v", err)
	}
	if got := <-seenSNI; got != "gateway.test" {
		t.Fatalf("TLS SNI = %q", got)
	}
	peers := server.ConnectionState().PeerCertificates
	if len(peers) == 0 || !peers[0].PublicKey.(*ecdsa.PublicKey).Equal(&actorKey.PublicKey) {
		t.Fatal("gateway did not receive the CSR-bound actor certificate")
	}
}

func TestCanonicalActorEgressDestinationPreservesClusterDNS(t *testing.T) {
	for input, want := range map[string]string{
		"Service.Namespace.SVC:0443": "service.namespace.svc:443",
		"10.0.0.4:8443":              "10.0.0.4:8443",
		"[2001:db8::1]:443":          "[2001:db8::1]:443",
	} {
		got, err := canonicalActorEgressDestination(input)
		if err != nil || got != want {
			t.Errorf("canonicalActorEgressDestination(%q) = (%q, %v), want %q", input, got, err, want)
		}
	}
	for _, invalid := range []string{"service.namespace.svc", "bad_name:443", "service.namespace.svc:0", " service.namespace.svc:443"} {
		if got, err := canonicalActorEgressDestination(invalid); err == nil {
			t.Errorf("canonicalActorEgressDestination(%q) = %q, want rejection", invalid, got)
		}
	}
}

func TestActorEgressTLSConfigFailsClosed(t *testing.T) {
	actorKey := testECDSAKey(t)
	gatewayCA, _ := testCA(t, "gateway-root")
	base := testActorEgressCredential(t, &actorKey.PublicKey, gatewayCA)
	tests := []struct {
		name       string
		credential func() *externalproviderpb.ActorEgressOpenAck
		key        *ecdsa.PrivateKey
		identity   ActorEgressIdentity
	}{
		{name: "wrong private key", credential: func() *externalproviderpb.ActorEgressOpenAck { return cloneActorCredential(base) }, key: testECDSAKey(t), identity: testActorEgressIdentity},
		{name: "wrong Actor", credential: func() *externalproviderpb.ActorEgressOpenAck { return cloneActorCredential(base) }, key: actorKey, identity: ActorEgressIdentity{Atespace: "tenant-a", Name: "actor-b", UID: testActorUID}},
		{name: "oversized chain", credential: func() *externalproviderpb.ActorEgressOpenAck {
			value := cloneActorCredential(base)
			value.CertificateChainDer = make([][]byte, maximumActorEgressChainLength+1)
			return value
		}, key: actorKey, identity: testActorEgressIdentity},
		{name: "oversized trust", credential: func() *externalproviderpb.ActorEgressOpenAck {
			value := cloneActorCredential(base)
			value.GatewayTrustBundlePem = make([]byte, maximumActorEgressTrustBytes+1)
			return value
		}, key: actorKey, identity: testActorEgressIdentity},
		{name: "IP SNI", credential: func() *externalproviderpb.ActorEgressOpenAck {
			value := cloneActorCredential(base)
			value.GatewayServerName = "127.0.0.1"
			return value
		}, key: actorKey, identity: testActorEgressIdentity},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := actorEgressTLSConfig(test.credential(), test.key, testRegistration, "slot-a", 9, test.identity); !errors.Is(err, ErrActorEgressUnavailable) {
				t.Fatalf("actorEgressTLSConfig() error = %v", err)
			}
		})
	}
}

func TestOpenActorEgressChannelUsesV3CSRAndConsumesCredentialAck(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	stream := newActorEgressTestStream(ctx)
	session := newLiveSession(ctx, cancel, stream, preparedSession{
		registrationUID: testRegistration,
		slotSet:         map[string]struct{}{"slot-a": {}},
	})
	session.stateMu.Lock()
	session.generation = 9
	session.maxOpen = 2
	session.maxData = 4096
	session.stateMu.Unlock()
	result := make(chan struct {
		connection *executionConn
		config     *tls.Config
		err        error
	}, 1)
	go func() {
		connection, config, err := session.openActorEgressChannel(ctx, "slot-a", testActorEgressIdentity)
		result <- struct {
			connection *executionConn
			config     *tls.Config
			err        error
		}{connection, config, err}
	}()
	open := <-stream.sent
	if open.GetSessionGeneration() != 9 || open.GetOpen().GetChannelId() != 1 ||
		open.GetOpen().GetKind() != externalproviderpb.ChannelKind_CHANNEL_KIND_ACTOR_EGRESS ||
		open.GetOpen().GetSlotId() != "slot-a" {
		t.Fatalf("Actor egress Open = %v", open)
	}
	csrDER := open.GetOpen().GetActorEgress().GetCertificateSigningRequestDer()
	if len(csrDER) == 0 || len(csrDER) > maximumActorEgressCSRBytes {
		t.Fatalf("CSR length = %d", len(csrDER))
	}
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil || csr.CheckSignature() != nil || csr.Subject.String() != "" || len(csr.Extensions) != 0 || len(csr.Attributes) != 0 {
		t.Fatalf("CSR is not a signed key-only request: %v", err)
	}
	publicKey, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || publicKey.Curve != elliptic.P256() {
		t.Fatal("CSR did not use ECDSA P-256")
	}
	gatewayCA, _ := testCA(t, "gateway-root")
	credential := testActorEgressCredential(t, publicKey, gatewayCA)
	if err := session.applyServerOpenAck(&externalproviderpb.OpenChannelAck{
		ChannelId:   1,
		Accepted:    true,
		ActorEgress: credential,
	}); err != nil {
		t.Fatal(err)
	}
	opened := <-result
	if opened.err != nil || opened.connection == nil || opened.config == nil {
		t.Fatalf("openActorEgressChannel() = (%v, %v, %v)", opened.connection, opened.config, opened.err)
	}
	session.stateMu.Lock()
	channel := session.channels[1]
	accepted := channel != nil && channel.phase == executionChannelAccepted && channel.actorEgressKey == nil
	session.stateMu.Unlock()
	if !accepted {
		t.Fatal("accepted Actor egress channel retained the private key or wrong phase")
	}
	cancel(ErrSessionClosed)
	session.shutdown()
}

func TestActorEgressAckRejectsMalformedAndDiscardsPeerText(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	stream := newActorEgressTestStream(ctx)
	session := newLiveSession(ctx, cancel, stream, preparedSession{
		registrationUID: testRegistration,
		slotSet:         map[string]struct{}{"slot-a": {}},
	})
	session.stateMu.Lock()
	session.generation = 3
	session.maxOpen = 1
	session.maxData = 1024
	session.stateMu.Unlock()
	result := make(chan error, 1)
	go func() {
		_, _, err := session.openActorEgressChannel(ctx, "slot-a", testActorEgressIdentity)
		result <- err
	}()
	<-stream.sent
	const peerText = "peer-secret-detail"
	if err := session.applyServerOpenAck(&externalproviderpb.OpenChannelAck{ChannelId: 1, ErrorMessage: peerText}); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, ErrActorEgressRejected) || stringsContains(err.Error(), peerText) {
		t.Fatalf("rejected Open error = %v", err)
	}
	cancel(ErrSessionClosed)
	session.shutdown()
}

type actorEgressTestStream struct {
	ctx  context.Context
	sent chan *externalproviderpb.ClientFrame
}

func newActorEgressTestStream(ctx context.Context) *actorEgressTestStream {
	return &actorEgressTestStream{ctx: ctx, sent: make(chan *externalproviderpb.ClientFrame, 8)}
}

func (stream *actorEgressTestStream) Send(frame *externalproviderpb.ClientFrame) error {
	select {
	case stream.sent <- frame:
		return nil
	case <-stream.ctx.Done():
		return stream.ctx.Err()
	}
}
func (*actorEgressTestStream) Recv() (*externalproviderpb.ServerFrame, error) { return nil, io.EOF }
func (*actorEgressTestStream) Header() (metadata.MD, error)                   { return nil, nil }
func (*actorEgressTestStream) Trailer() metadata.MD                           { return nil }
func (*actorEgressTestStream) CloseSend() error                               { return nil }
func (stream *actorEgressTestStream) Context() context.Context                { return stream.ctx }
func (*actorEgressTestStream) SendMsg(any) error                              { return nil }
func (*actorEgressTestStream) RecvMsg(any) error                              { return io.EOF }

var _ grpc.BidiStreamingClient[externalproviderpb.ClientFrame, externalproviderpb.ServerFrame] = (*actorEgressTestStream)(nil)

func testActorEgressCredential(t *testing.T, publicKey *ecdsa.PublicKey, gatewayCA *x509.Certificate) *externalproviderpb.ActorEgressOpenAck {
	t.Helper()
	issuer, issuerKey := testCA(t, "actor-root")
	now := time.Now()
	actorClaim, _ := json.Marshal(actorIdentityClaim{Atespace: "tenant-a", ActorName: "actor-a", ActorUid: testActorUID, Purpose: "atunnel"})
	routeClaim, _ := json.Marshal(externalRouteBindingClaim{
		Version: 1, RegistrationUID: testRegistration, SlotID: "slot-a", WorkerUID: testWorkerUID,
		SessionGeneration: 9, ExecutionIdentity: "execution-a",
	})
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		NotBefore:             now.Add(-actorEgressClockSkew),
		NotAfter:              now.Add(-actorEgressClockSkew).Add(maximumActorEgressCertificateTTL),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		ExtraExtensions: []pkix.Extension{
			{Id: asn1.ObjectIdentifier(actorIdentityOID), Value: actorClaim},
			{Id: asn1.ObjectIdentifier(externalRouteBindingOID), Value: routeClaim},
		},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, template, issuer, publicKey, issuerKey)
	if err != nil {
		t.Fatal(err)
	}
	return &externalproviderpb.ActorEgressOpenAck{
		CertificateChainDer:   [][]byte{leafDER},
		GatewayServerName:     "gateway.test",
		GatewayTrustBundlePem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gatewayCA.Raw}),
	}
}

func testCA(t *testing.T, name string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key := testECDSAKey(t)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, key
}

func testServerCertificate(t *testing.T, issuer *x509.Certificate, issuerKey *ecdsa.PrivateKey, name string) tls.Certificate {
	t.Helper()
	key := testECDSAKey(t)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		DNSNames:     []string{name},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, issuerKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func testECDSAKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func cloneActorCredential(value *externalproviderpb.ActorEgressOpenAck) *externalproviderpb.ActorEgressOpenAck {
	return &externalproviderpb.ActorEgressOpenAck{
		CertificateChainDer:   slices.Clone(value.CertificateChainDer),
		GatewayServerName:     value.GatewayServerName,
		GatewayTrustBundlePem: slices.Clone(value.GatewayTrustBundlePem),
	}
}

func stringsContains(value, fragment string) bool {
	return len(fragment) != 0 && len(value) >= len(fragment) && bytesContains([]byte(value), []byte(fragment))
}

func bytesContains(value, fragment []byte) bool {
	for index := 0; index+len(fragment) <= len(value); index++ {
		if slices.Equal(value[index:index+len(fragment)], fragment) {
			return true
		}
	}
	return false
}
