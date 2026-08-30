package managedtransport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTransportV2KnownHMACVectorsUseDecodedKeyBytes(t *testing.T) {
	key := decodeToken(testToken)
	defer zeroBytes(key)
	clientNonce := bytes.Repeat([]byte{'a'}, v2HexBytes)
	serverNonce := bytes.Repeat([]byte{'b'}, v2HexBytes)
	defer zeroBytes(clientNonce)
	defer zeroBytes(serverNonce)
	serverProof := v2Proof(key, "server:", clientNonce, serverNonce)
	clientProof := v2Proof(key, "client:", clientNonce, serverNonce)
	defer zeroBytes(serverProof)
	defer zeroBytes(clientProof)
	if string(serverProof) != "71401780aa52dd0a7dcc78faf89086aa1a81c4f4b9e0a36a61f225fd9115d2ff" {
		t.Fatal("v2 server proof does not match the decoded-key vector")
	}
	if string(clientProof) != "7c68619ff825af24aac54cbf15d20efddf707d573579eb51788c636d455eecd1" {
		t.Fatal("v2 client proof does not match the decoded-key vector")
	}
}

func TestTransportV2MutuallyAuthenticatesPartialIOWithoutSendingRawKey(t *testing.T) {
	rawClient, rawServer := net.Pipe()
	client := &v2RecordingConn{Conn: rawClient, maximumRead: 4, maximumWrite: 3}
	server := &v2RecordingConn{Conn: rawServer, maximumRead: 5, maximumWrite: 2}
	listener, err := WrapListenerV2(&singleUseListener{connection: server}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = client.Close()
		_ = accepted.Close()
		_ = listener.Close()
	})

	payload := []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
	serverResult := make(chan error, 1)
	go func() {
		provided := make([]byte, len(payload))
		_, err := io.ReadFull(accepted, provided)
		if err == nil && !bytes.Equal(provided, payload) {
			err = errors.New("application payload changed")
		}
		serverResult <- err
	}()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := AuthenticateV2(ctx, client, testToken); err != nil {
		t.Fatalf("AuthenticateV2() = %v", err)
	}
	if err := writeComplete(ctx, client, payload); err != nil {
		t.Fatal(err)
	}
	if err := <-serverResult; err != nil {
		t.Fatal(err)
	}

	clientBytes := client.writtenSnapshot()
	wantClientBytes := v2HelloLength + v2ProofLength + len(payload)
	if len(clientBytes) != wantClientBytes {
		t.Fatalf("client bytes = %d, want %d", len(clientBytes), wantClientBytes)
	}
	hello := clientBytes[:v2HelloLength]
	proof := clientBytes[v2HelloLength : v2HelloLength+v2ProofLength]
	if bytes.Contains(clientBytes[:v2HelloLength+v2ProofLength], []byte(testToken)) {
		t.Fatal("v2 client handshake exposed the raw transport token")
	}
	if string(hello[:len(v2HelloPrefix)]) != v2HelloPrefix || hello[len(hello)-1] != '\n' || !isLowerHex(hello[len(v2HelloPrefix):len(hello)-1]) {
		t.Fatal("v2 HELLO framing is not exact")
	}
	if string(proof[:len(v2ProofPrefix)]) != v2ProofPrefix || proof[len(proof)-1] != '\n' || !isLowerHex(proof[len(v2ProofPrefix):len(proof)-1]) {
		t.Fatal("v2 PROOF framing is not exact")
	}

	challenge := server.writtenSnapshot()
	if len(challenge) != v2ChallengeLength || bytes.Contains(challenge, []byte(testToken)) {
		t.Fatal("v2 CHALLENGE length is invalid or exposed the raw transport token")
	}
	if string(challenge[:len(v2ChallengePrefix)]) != v2ChallengePrefix || challenge[len(challenge)-1] != '\n' {
		t.Fatal("v2 CHALLENGE framing is not exact")
	}
	serverNonceStart := len(v2ChallengePrefix)
	serverNonceEnd := serverNonceStart + v2HexBytes
	if !isLowerHex(challenge[serverNonceStart:serverNonceEnd]) || challenge[serverNonceEnd] != ' ' || !isLowerHex(challenge[serverNonceEnd+1:len(challenge)-1]) {
		t.Fatal("v2 CHALLENGE nonce or proof is not strict lowercase hex")
	}
	clientDeadlines := client.deadlineSnapshot()
	if len(clientDeadlines) < 2 || clientDeadlines[0].IsZero() || !clientDeadlines[len(clientDeadlines)-1].IsZero() {
		t.Fatal("v2 client authentication deadline was not bounded and cleared")
	}
}

func TestTransportV2RejectsReplayedServerChallengeWithoutSendingClientProof(t *testing.T) {
	key := decodeToken(testToken)
	staleClientNonce := bytes.Repeat([]byte{'a'}, v2HexBytes)
	staleServerNonce := bytes.Repeat([]byte{'b'}, v2HexBytes)
	staleChallenge := v2ChallengeLine(key, staleClientNonce, staleServerNonce)
	zeroBytes(key)
	zeroBytes(staleClientNonce)
	zeroBytes(staleServerNonce)
	defer zeroBytes(staleChallenge)

	rawClient, server := net.Pipe()
	client := &v2RecordingConn{Conn: rawClient}
	defer client.Close()
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		defer server.Close()
		hello := make([]byte, v2HelloLength)
		if _, err := io.ReadFull(server, hello); err == nil {
			_, _ = server.Write(staleChallenge)
		}
		zeroBytes(hello)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := authenticateV2(ctx, client, testToken, bytes.NewReader(bytes.Repeat([]byte{0x22}, v2NonceBytes)))
	if !errors.Is(err, ErrMutualAuthentication) {
		t.Fatalf("replayed server challenge error = %v, want ErrMutualAuthentication", err)
	}
	written := client.writtenSnapshot()
	if len(written) != v2HelloLength {
		t.Fatalf("client sent %d bytes after invalid server proof, want HELLO only", len(written))
	}
	if errorText := err.Error(); strings.Contains(errorText, testToken) {
		t.Fatal("v2 replay error reflected the transport key")
	}
	<-peerDone
}

func TestTransportV2ServerRejectsReplayedClientTranscriptForFreshChallenge(t *testing.T) {
	key := decodeToken(testToken)
	clientNonce := bytes.Repeat([]byte{'a'}, v2HexBytes)
	staleServerNonce := bytes.Repeat([]byte{'b'}, v2HexBytes)
	hello := v2HelloLine(clientNonce)
	staleProof := v2ProofLine(key, clientNonce, staleServerNonce)
	zeroBytes(key)
	zeroBytes(clientNonce)
	zeroBytes(staleServerNonce)
	defer zeroBytes(hello)
	defer zeroBytes(staleProof)

	client, server := net.Pipe()
	listener, err := wrapListenerV2(
		&singleUseListener{connection: server}, testToken,
		bytes.NewReader(bytes.Repeat([]byte{0x33}, v2NonceBytes)),
	)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()
	defer listener.Close()
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		defer client.Close()
		if _, err := client.Write(hello); err != nil {
			return
		}
		challenge := make([]byte, v2ChallengeLength)
		if _, err := io.ReadFull(client, challenge); err == nil {
			_, _ = client.Write(staleProof)
		}
		zeroBytes(challenge)
	}()
	count, err := accepted.Read(make([]byte, 1))
	if count != 0 || !errors.Is(err, ErrMutualAuthentication) {
		t.Fatalf("replayed client transcript Read() = %d, %v", count, err)
	}
	<-clientDone
}

func TestTransportV2RejectsWrongServerProofWithoutSendingClientProof(t *testing.T) {
	rawClient, server := net.Pipe()
	client := &v2RecordingConn{Conn: rawClient}
	defer client.Close()
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		defer server.Close()
		hello := make([]byte, v2HelloLength)
		if _, err := io.ReadFull(server, hello); err == nil {
			challenge := append([]byte(v2ChallengePrefix), bytes.Repeat([]byte{'a'}, v2HexBytes)...)
			challenge = append(challenge, ' ')
			challenge = append(challenge, bytes.Repeat([]byte{'0'}, v2HexBytes)...)
			challenge = append(challenge, '\n')
			_, _ = server.Write(challenge)
			zeroBytes(challenge)
		}
		zeroBytes(hello)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := AuthenticateV2(ctx, client, testToken); !errors.Is(err, ErrMutualAuthentication) {
		t.Fatalf("wrong server proof error = %v, want ErrMutualAuthentication", err)
	}
	if written := client.writtenSnapshot(); len(written) != v2HelloLength {
		t.Fatalf("client sent %d bytes after wrong server proof, want HELLO only", len(written))
	}
	<-peerDone
}

func TestTransportV2ClientCancellationBoundsSilentServer(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	peerDone := make(chan struct{})
	releasePeer := make(chan struct{})
	go func() {
		defer close(peerDone)
		defer server.Close()
		hello := make([]byte, v2HelloLength)
		_, _ = io.ReadFull(server, hello)
		zeroBytes(hello)
		<-releasePeer
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := AuthenticateV2(ctx, client, testToken)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("silent server error = %v, want context deadline", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("silent server cancellation took %s", elapsed)
	}
	close(releasePeer)
	_ = server.Close()
	<-peerDone
}

func TestTransportV2ServerDeadlineBoundsSilentClient(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	listener, err := WrapListenerV2(&singleUseListener{connection: server}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()
	defer listener.Close()
	if err := accepted.SetReadDeadline(time.Now().Add(75 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	count, err := accepted.Read(make([]byte, 1))
	if count != 0 || !errors.Is(err, ErrMutualAuthentication) {
		t.Fatalf("silent v2 client Read() = %d, %v", count, err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("silent v2 client rejection took %s", elapsed)
	}
}

func TestTransportV2ServerRejectsMalformedHello(t *testing.T) {
	nonce := bytes.Repeat([]byte{'a'}, v2HexBytes)
	validHello := v2HelloLine(nonce)
	zeroBytes(nonce)
	defer zeroBytes(validHello)
	tests := []struct {
		name   string
		mutate func([]byte)
	}{
		{name: "uppercase nonce", mutate: func(line []byte) { line[len(v2HelloPrefix)] = 'A' }},
		{name: "wrong prefix", mutate: func(line []byte) { line[0] = 'X' }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			hello := bytes.Clone(validHello)
			test.mutate(hello)
			defer zeroBytes(hello)
			client, server := net.Pipe()
			listener, err := WrapListenerV2(&singleUseListener{connection: server}, testToken)
			if err != nil {
				t.Fatal(err)
			}
			accepted, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer accepted.Close()
			defer listener.Close()
			writeDone := make(chan struct{})
			go func() {
				_, _ = client.Write(hello)
				_ = client.Close()
				close(writeDone)
			}()
			count, err := accepted.Read(make([]byte, 1))
			if count != 0 || !errors.Is(err, ErrMutualAuthentication) {
				t.Fatalf("malformed HELLO Read() = %d, %v", count, err)
			}
			<-writeDone
		})
	}
}

func TestTransportV2ServerRejectsWrongClientProof(t *testing.T) {
	clientNonce := bytes.Repeat([]byte{'a'}, v2HexBytes)
	hello := v2HelloLine(clientNonce)
	zeroBytes(clientNonce)
	defer zeroBytes(hello)
	client, server := net.Pipe()
	listener, err := wrapListenerV2(
		&singleUseListener{connection: server}, testToken,
		bytes.NewReader(bytes.Repeat([]byte{0x44}, v2NonceBytes)),
	)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()
	defer listener.Close()
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		defer client.Close()
		if _, err := client.Write(hello); err != nil {
			return
		}
		challenge := make([]byte, v2ChallengeLength)
		if _, err := io.ReadFull(client, challenge); err == nil {
			proof := append([]byte(v2ProofPrefix), bytes.Repeat([]byte{'0'}, v2HexBytes)...)
			proof = append(proof, '\n')
			_, _ = client.Write(proof)
			zeroBytes(proof)
		}
		zeroBytes(challenge)
	}()
	count, err := accepted.Read(make([]byte, 1))
	if count != 0 || !errors.Is(err, ErrMutualAuthentication) {
		t.Fatalf("wrong client PROOF Read() = %d, %v", count, err)
	}
	<-clientDone
}

type v2RecordingConn struct {
	net.Conn
	maximumRead  int
	maximumWrite int

	mu        sync.Mutex
	written   bytes.Buffer
	deadlines []time.Time
}

func (connection *v2RecordingConn) Read(destination []byte) (int, error) {
	if connection.maximumRead > 0 && len(destination) > connection.maximumRead {
		destination = destination[:connection.maximumRead]
	}
	return connection.Conn.Read(destination)
}

func (connection *v2RecordingConn) Write(source []byte) (int, error) {
	if connection.maximumWrite > 0 && len(source) > connection.maximumWrite {
		source = source[:connection.maximumWrite]
	}
	count, err := connection.Conn.Write(source)
	if count > 0 {
		connection.mu.Lock()
		_, _ = connection.written.Write(source[:count])
		connection.mu.Unlock()
	}
	return count, err
}

func (connection *v2RecordingConn) SetDeadline(deadline time.Time) error {
	connection.mu.Lock()
	connection.deadlines = append(connection.deadlines, deadline)
	connection.mu.Unlock()
	return connection.Conn.SetDeadline(deadline)
}

func (connection *v2RecordingConn) writtenSnapshot() []byte {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	return bytes.Clone(connection.written.Bytes())
}

func (connection *v2RecordingConn) deadlineSnapshot() []time.Time {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	return append([]time.Time(nil), connection.deadlines...)
}
