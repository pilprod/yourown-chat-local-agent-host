package managedtransport

import (
	"context"
	"crypto/hmac"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

const (
	v2HelloPrefix     = "KAGENT-MANAGED-RUNTIME/2 HELLO "
	v2ChallengePrefix = "KAGENT-MANAGED-RUNTIME/2 CHALLENGE "
	v2ProofPrefix     = "KAGENT-MANAGED-RUNTIME/2 PROOF "
	v2NonceBytes      = 32
	v2HexBytes        = 64
	v2HelloLength     = len(v2HelloPrefix) + v2HexBytes + 1
	v2ChallengeLength = len(v2ChallengePrefix) + v2HexBytes + 1 + v2HexBytes + 1
	v2ProofLength     = len(v2ProofPrefix) + v2HexBytes + 1
)

// Protocol selects the exact local managed-runtime connection authentication
// ABI. The zero value intentionally preserves the legacy v1 preamble.
type Protocol uint8

const (
	ProtocolV1 Protocol = iota
	ProtocolV2
)

var (
	// ErrMutualAuthentication reports a v2 framing, proof, timeout, or I/O
	// failure without reflecting credentials, nonces, proofs, or peer details.
	ErrMutualAuthentication = errors.New("managed runtime mutual authentication failed")
)

// AuthenticateClient applies the selected client-side transport protocol.
func AuthenticateClient(ctx context.Context, connection net.Conn, token string, protocol Protocol) error {
	switch protocol {
	case ProtocolV1:
		return WritePreamble(ctx, connection, token)
	case ProtocolV2:
		return AuthenticateV2(ctx, connection, token)
	default:
		return ErrMutualAuthentication
	}
}

// AuthenticateV2 performs the v2 mutual challenge/response before returning
// the connection to its caller. The raw transport key is never written to the
// connection, and the client proof is withheld until the server proves the key.
func AuthenticateV2(ctx context.Context, connection net.Conn, token string) error {
	return authenticateV2(ctx, connection, token, cryptorand.Reader)
}

func authenticateV2(ctx context.Context, connection net.Conn, token string, nonceSource io.Reader) (result error) {
	if err := ValidateToken(token); err != nil {
		return err
	}
	if ctx == nil || connection == nil || nonceSource == nil {
		return ErrMutualAuthentication
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	key := decodeToken(token)
	defer zeroBytes(key)
	clientNonce, err := newNonce(nonceSource)
	if err != nil {
		return ErrMutualAuthentication
	}
	defer zeroBytes(clientNonce)

	deadline := time.Now().Add(authenticationTimeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	if err := connection.SetDeadline(deadline); err != nil {
		return ErrMutualAuthentication
	}
	cancelDeadlineDone := make(chan struct{})
	stopCancelDeadline := context.AfterFunc(ctx, func() {
		_ = connection.SetDeadline(time.Now())
		close(cancelDeadlineDone)
	})
	defer func() {
		if !stopCancelDeadline() {
			<-cancelDeadlineDone
		}
		if err := connection.SetDeadline(time.Time{}); err != nil && result == nil {
			result = ErrMutualAuthentication
		}
	}()

	hello := v2HelloLine(clientNonce)
	defer zeroBytes(hello)
	if err := writeComplete(ctx, connection, hello); err != nil {
		if contextErr := authenticationContextError(ctx); contextErr != nil {
			return contextErr
		}
		return ErrMutualAuthentication
	}

	challenge := make([]byte, v2ChallengeLength)
	_, readErr := io.ReadFull(connection, challenge)
	if contextErr := authenticationContextError(ctx); contextErr != nil {
		zeroBytes(challenge)
		return contextErr
	}
	valid, serverNonce := validateV2Challenge(key, clientNonce, challenge)
	if readErr != nil || !valid {
		zeroBytes(challenge)
		return ErrMutualAuthentication
	}
	proof := v2ProofLine(key, clientNonce, serverNonce)
	zeroBytes(challenge)
	defer zeroBytes(proof)
	if err := writeComplete(ctx, connection, proof); err != nil {
		if contextErr := authenticationContextError(ctx); contextErr != nil {
			return contextErr
		}
		return ErrMutualAuthentication
	}
	return nil
}

func authenticationContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// WrapListenerV2 returns a listener that completes a fresh server challenge
// and verifies the matching client proof before exposing application I/O.
func WrapListenerV2(listener net.Listener, token string) (net.Listener, error) {
	return wrapListenerV2(listener, token, cryptorand.Reader)
}

func wrapListenerV2(listener net.Listener, token string, nonceSource io.Reader) (net.Listener, error) {
	if listener == nil || nonceSource == nil {
		return nil, ErrMutualAuthentication
	}
	if err := ValidateToken(token); err != nil {
		return nil, err
	}
	temporary := decodeToken(token)
	var key [sha256.Size]byte
	copy(key[:], temporary)
	zeroBytes(temporary)
	return &mutuallyAuthenticatedListener{Listener: listener, key: key, nonceSource: nonceSource}, nil
}

type mutuallyAuthenticatedListener struct {
	net.Listener

	mu          sync.Mutex
	key         [sha256.Size]byte
	nonceSource io.Reader
	closed      bool
}

func (listener *mutuallyAuthenticatedListener) Accept() (net.Conn, error) {
	connection, err := listener.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if connection == nil {
		return nil, ErrMutualAuthentication
	}
	listener.mu.Lock()
	if listener.closed {
		listener.mu.Unlock()
		_ = connection.Close()
		return nil, net.ErrClosed
	}
	key := listener.key
	nonceSource := listener.nonceSource
	listener.mu.Unlock()
	return &mutuallyAuthenticatedConn{Conn: connection, key: key, nonceSource: nonceSource}, nil
}

func (listener *mutuallyAuthenticatedListener) Close() error {
	listener.mu.Lock()
	listener.closed = true
	zeroBytes(listener.key[:])
	listener.nonceSource = nil
	listener.mu.Unlock()
	return listener.Listener.Close()
}

type mutuallyAuthenticatedConn struct {
	net.Conn

	authMu        sync.Mutex
	state         authenticationState
	key           [sha256.Size]byte
	nonceSource   io.Reader
	readDeadline  time.Time
	writeDeadline time.Time
}

func (connection *mutuallyAuthenticatedConn) Read(destination []byte) (int, error) {
	if len(destination) == 0 {
		return 0, nil
	}
	if err := connection.authenticate(); err != nil {
		return 0, err
	}
	return connection.Conn.Read(destination)
}

func (connection *mutuallyAuthenticatedConn) Write(source []byte) (int, error) {
	if len(source) == 0 {
		return 0, nil
	}
	if err := connection.authenticate(); err != nil {
		return 0, err
	}
	return connection.Conn.Write(source)
}

func (connection *mutuallyAuthenticatedConn) authenticate() error {
	connection.authMu.Lock()
	defer connection.authMu.Unlock()
	switch connection.state {
	case authenticationAccepted:
		return nil
	case authenticationRejected:
		return ErrMutualAuthentication
	}

	authenticationDeadline := time.Now().Add(authenticationTimeout)
	for _, applicationDeadline := range []time.Time{connection.readDeadline, connection.writeDeadline} {
		if !applicationDeadline.IsZero() && applicationDeadline.Before(authenticationDeadline) {
			authenticationDeadline = applicationDeadline
		}
	}
	if err := connection.Conn.SetDeadline(authenticationDeadline); err != nil {
		return connection.reject()
	}

	hello := make([]byte, v2HelloLength)
	_, helloErr := io.ReadFull(connection.Conn, hello)
	validHello, clientNonce := validateV2Hello(hello)
	serverNonce := []byte(nil)
	challenge := []byte(nil)
	challengeErr := error(nil)
	proof := []byte(nil)
	proofErr := error(nil)
	validProof := false
	if helloErr == nil && validHello {
		serverNonce, challengeErr = newNonce(connection.nonceSource)
		if challengeErr == nil {
			challenge = v2ChallengeLine(connection.key[:], clientNonce, serverNonce)
			challengeErr = writeComplete(nil, connection.Conn, challenge)
		}
		if challengeErr == nil {
			proof = make([]byte, v2ProofLength)
			_, proofErr = io.ReadFull(connection.Conn, proof)
			validProof = validateV2Proof(connection.key[:], clientNonce, serverNonce, proof)
		}
	}
	zeroBytes(challenge)
	zeroBytes(proof)
	zeroBytes(serverNonce)
	zeroBytes(hello)
	zeroBytes(connection.key[:])
	connection.nonceSource = nil
	readDeadlineErr := connection.Conn.SetReadDeadline(connection.readDeadline)
	writeDeadlineErr := connection.Conn.SetWriteDeadline(connection.writeDeadline)
	if helloErr != nil || !validHello || challengeErr != nil || proofErr != nil || !validProof || readDeadlineErr != nil || writeDeadlineErr != nil {
		return connection.reject()
	}
	connection.state = authenticationAccepted
	return nil
}

func (connection *mutuallyAuthenticatedConn) reject() error {
	connection.state = authenticationRejected
	zeroBytes(connection.key[:])
	connection.nonceSource = nil
	_ = connection.Conn.Close()
	return ErrMutualAuthentication
}

func (connection *mutuallyAuthenticatedConn) Close() error {
	closeErr := connection.Conn.Close()
	connection.authMu.Lock()
	zeroBytes(connection.key[:])
	connection.nonceSource = nil
	connection.authMu.Unlock()
	return closeErr
}

func (connection *mutuallyAuthenticatedConn) SetDeadline(deadline time.Time) error {
	connection.authMu.Lock()
	defer connection.authMu.Unlock()
	if err := connection.Conn.SetDeadline(deadline); err != nil {
		return err
	}
	connection.readDeadline = deadline
	connection.writeDeadline = deadline
	return nil
}

func (connection *mutuallyAuthenticatedConn) SetReadDeadline(deadline time.Time) error {
	connection.authMu.Lock()
	defer connection.authMu.Unlock()
	if err := connection.Conn.SetReadDeadline(deadline); err != nil {
		return err
	}
	connection.readDeadline = deadline
	return nil
}

func (connection *mutuallyAuthenticatedConn) SetWriteDeadline(deadline time.Time) error {
	connection.authMu.Lock()
	defer connection.authMu.Unlock()
	if err := connection.Conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	connection.writeDeadline = deadline
	return nil
}

func validateV2Hello(line []byte) (bool, []byte) {
	if len(line) != v2HelloLength || string(line[:len(v2HelloPrefix)]) != v2HelloPrefix || line[len(line)-1] != '\n' {
		return false, nil
	}
	nonce := line[len(v2HelloPrefix) : len(line)-1]
	return isLowerHex(nonce), nonce
}

func validateV2Challenge(key, clientNonce, line []byte) (bool, []byte) {
	if len(line) != v2ChallengeLength || string(line[:len(v2ChallengePrefix)]) != v2ChallengePrefix || line[len(line)-1] != '\n' {
		return false, nil
	}
	serverNonceStart := len(v2ChallengePrefix)
	serverNonceEnd := serverNonceStart + v2HexBytes
	if line[serverNonceEnd] != ' ' {
		return false, nil
	}
	proofStart := serverNonceEnd + 1
	proofEnd := proofStart + v2HexBytes
	serverNonce := line[serverNonceStart:serverNonceEnd]
	providedProof := line[proofStart:proofEnd]
	if !isLowerHex(serverNonce) || !isLowerHex(providedProof) {
		return false, nil
	}
	expectedProof := v2Proof(key, "server:", clientNonce, serverNonce)
	matched := subtle.ConstantTimeCompare(providedProof, expectedProof) == 1
	zeroBytes(expectedProof)
	return matched, serverNonce
}

func validateV2Proof(key, clientNonce, serverNonce, line []byte) bool {
	if len(line) != v2ProofLength || string(line[:len(v2ProofPrefix)]) != v2ProofPrefix || line[len(line)-1] != '\n' {
		return false
	}
	providedProof := line[len(v2ProofPrefix) : len(line)-1]
	if !isLowerHex(providedProof) {
		return false
	}
	expectedProof := v2Proof(key, "client:", clientNonce, serverNonce)
	matched := subtle.ConstantTimeCompare(providedProof, expectedProof) == 1
	zeroBytes(expectedProof)
	return matched
}

func v2HelloLine(clientNonce []byte) []byte {
	line := make([]byte, 0, v2HelloLength)
	line = append(line, v2HelloPrefix...)
	line = append(line, clientNonce...)
	line = append(line, '\n')
	return line
}

func v2ChallengeLine(key, clientNonce, serverNonce []byte) []byte {
	proof := v2Proof(key, "server:", clientNonce, serverNonce)
	defer zeroBytes(proof)
	line := make([]byte, 0, v2ChallengeLength)
	line = append(line, v2ChallengePrefix...)
	line = append(line, serverNonce...)
	line = append(line, ' ')
	line = append(line, proof...)
	line = append(line, '\n')
	return line
}

func v2ProofLine(key, clientNonce, serverNonce []byte) []byte {
	proof := v2Proof(key, "client:", clientNonce, serverNonce)
	defer zeroBytes(proof)
	line := make([]byte, 0, v2ProofLength)
	line = append(line, v2ProofPrefix...)
	line = append(line, proof...)
	line = append(line, '\n')
	return line
}

func v2Proof(key []byte, label string, clientNonce, serverNonce []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(label))
	_, _ = mac.Write(clientNonce)
	_, _ = mac.Write([]byte{':'})
	_, _ = mac.Write(serverNonce)
	digest := mac.Sum(nil)
	proof := make([]byte, hex.EncodedLen(len(digest)))
	hex.Encode(proof, digest)
	zeroBytes(digest)
	return proof
}

func newNonce(source io.Reader) ([]byte, error) {
	raw := make([]byte, v2NonceBytes)
	if _, err := io.ReadFull(source, raw); err != nil {
		zeroBytes(raw)
		return nil, err
	}
	nonce := make([]byte, v2HexBytes)
	hex.Encode(nonce, raw)
	zeroBytes(raw)
	return nonce, nil
}

func decodeToken(token string) []byte {
	key := make([]byte, sha256.Size)
	for index := range key {
		key[index] = decodeHexNibble(token[index*2])<<4 | decodeHexNibble(token[index*2+1])
	}
	return key
}

func decodeHexNibble(value byte) byte {
	if value >= '0' && value <= '9' {
		return value - '0'
	}
	return value - 'a' + 10
}

func isLowerHex(value []byte) bool {
	if len(value) != v2HexBytes {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func writeComplete(ctx context.Context, connection net.Conn, payload []byte) error {
	for written := 0; written < len(payload); {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		count, err := connection.Write(payload[written:])
		if count < 0 || count > len(payload)-written {
			return io.ErrShortWrite
		}
		written += count
		if err != nil {
			return err
		}
		if count == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}

var _ net.Listener = (*mutuallyAuthenticatedListener)(nil)
var _ net.Conn = (*mutuallyAuthenticatedConn)(nil)
