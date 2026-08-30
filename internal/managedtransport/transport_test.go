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

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestWrappedListenerAuthenticatesAndPreservesPayload(t *testing.T) {
	client, rawServer := net.Pipe()
	server := &deadlineRecordingConn{Conn: rawServer}
	listener, err := WrapListener(&singleUseListener{connection: server}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()

	payload := []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
	clientResult := make(chan error, 1)
	go func() {
		defer client.Close()
		if err := WritePreamble(context.Background(), client, testToken); err != nil {
			clientResult <- err
			return
		}
		clientResult <- writeAll(client, payload)
	}()

	got, err := io.ReadAll(accepted)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("authenticated payload = %q, want %q", got, payload)
	}
	if err := <-clientResult; err != nil {
		t.Fatal(err)
	}
	deadlines := server.readDeadlineSnapshot()
	if len(deadlines) < 2 || deadlines[0].IsZero() || !deadlines[len(deadlines)-1].IsZero() {
		t.Fatalf("authentication read deadlines = %v, want bounded then cleared", deadlines)
	}
}

func TestWrappedListenerRestoresApplicationReadDeadline(t *testing.T) {
	client, rawServer := net.Pipe()
	server := &deadlineRecordingConn{Conn: rawServer}
	listener, err := WrapListener(&singleUseListener{connection: server}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()
	applicationDeadline := time.Now().Add(30 * time.Second)
	if err := accepted.SetReadDeadline(applicationDeadline); err != nil {
		t.Fatal(err)
	}
	clientResult := make(chan error, 1)
	go func() {
		defer client.Close()
		if err := WritePreamble(context.Background(), client, testToken); err != nil {
			clientResult <- err
			return
		}
		clientResult <- writeAll(client, []byte("x"))
	}()
	buffer := make([]byte, 1)
	if _, err := io.ReadFull(accepted, buffer); err != nil {
		t.Fatal(err)
	}
	if err := <-clientResult; err != nil {
		t.Fatal(err)
	}
	deadlines := server.readDeadlineSnapshot()
	if len(deadlines) < 3 || !deadlines[len(deadlines)-1].Equal(applicationDeadline) {
		t.Fatalf("last read deadline = %v, want restored %v", deadlines, applicationDeadline)
	}
}

func TestWrappedConnectionAuthenticatesConcurrentFirstReadsOnce(t *testing.T) {
	client, server := net.Pipe()
	listener, err := WrapListener(&singleUseListener{connection: server}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()
	clientResult := make(chan error, 1)
	go func() {
		defer client.Close()
		if err := WritePreamble(context.Background(), client, testToken); err != nil {
			clientResult <- err
			return
		}
		clientResult <- writeAll(client, []byte("xy"))
	}()

	type readResult struct {
		value byte
		err   error
	}
	results := make(chan readResult, 2)
	for range 2 {
		go func() {
			buffer := make([]byte, 1)
			_, err := io.ReadFull(accepted, buffer)
			results <- readResult{value: buffer[0], err: err}
		}()
	}
	first, second := <-results, <-results
	if first.err != nil || second.err != nil {
		t.Fatalf("concurrent authenticated reads failed: %v, %v", first.err, second.err)
	}
	values := []byte{first.value, second.value}
	if values[0] > values[1] {
		values[0], values[1] = values[1], values[0]
	}
	if string(values) != "xy" {
		t.Fatalf("concurrent authenticated payload = %q, want xy", values)
	}
	if err := <-clientResult; err != nil {
		t.Fatal(err)
	}
}

func TestWrappedListenerRejectsMissingAndInvalidPreambles(t *testing.T) {
	for _, test := range []struct {
		name  string
		input []byte
	}{
		{name: "missing", input: []byte("GET /readyz HTTP/1.1\r\n\r\n")},
		{name: "wrong token", input: append(preamble(strings.Repeat("a", 64)), []byte("GET /readyz HTTP/1.1\r\n\r\n")...)},
		{name: "wrong prefix", input: append([]byte("X"+string(preamble(testToken)[1:])), []byte("GET /readyz HTTP/1.1\r\n\r\n")...)},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, server := net.Pipe()
			listener, err := WrapListener(&singleUseListener{connection: server}, testToken)
			if err != nil {
				t.Fatal(err)
			}
			accepted, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer accepted.Close()
			writeDone := make(chan struct{})
			go func() {
				_, _ = client.Write(test.input)
				_ = client.Close()
				close(writeDone)
			}()

			buffer := make([]byte, 256)
			count, err := accepted.Read(buffer)
			if count != 0 || !errors.Is(err, ErrAuthentication) {
				t.Fatalf("unauthenticated Read() = %d, %v; want 0, ErrAuthentication", count, err)
			}
			if bytes.Contains(buffer[:count], []byte("HTTP")) {
				t.Fatal("unauthenticated HTTP bytes reached the application")
			}
			<-writeDone
		})
	}
}

func TestWrappedListenerBoundsSilentPreamble(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	listener, err := WrapListener(&singleUseListener{connection: server}, testToken)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()

	started := time.Now()
	count, err := accepted.Read(make([]byte, 1))
	elapsed := time.Since(started)
	if count != 0 || !errors.Is(err, ErrAuthentication) {
		t.Fatalf("silent preamble Read() = %d, %v; want 0, ErrAuthentication", count, err)
	}
	if elapsed < authenticationTimeout/2 || elapsed > authenticationTimeout+time.Second {
		t.Fatalf("silent preamble rejected after %s, want bounded near %s", elapsed, authenticationTimeout)
	}
}

func TestWritePreambleCompletesPartialWritesAndClearsDeadline(t *testing.T) {
	connection := &partialWriteConn{maximum: 3}
	if err := WritePreamble(context.Background(), connection, testToken); err != nil {
		t.Fatal(err)
	}
	if got, want := connection.Bytes(), preamble(testToken); !bytes.Equal(got, want) {
		t.Fatalf("written preamble = %q, want exact bounded preamble", got)
	}
	if connection.writeCalls < 2 {
		t.Fatalf("Write() calls = %d, want partial-write loop", connection.writeCalls)
	}
	if !connection.writeDeadlineSnapshot().IsZero() {
		t.Fatal("WritePreamble did not clear its write deadline")
	}
}

func TestTokenValidationFailsClosedWithoutReflection(t *testing.T) {
	for _, token := range []string{
		"",
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		strings.Repeat("A", 64),
		strings.Repeat("g", 64),
	} {
		if err := ValidateToken(token); !errors.Is(err, ErrInvalidToken) || strings.Contains(err.Error(), token) && token != "" {
			t.Fatalf("ValidateToken() error = %v, want sanitized ErrInvalidToken", err)
		}
		if _, err := WrapListener(&singleUseListener{}, token); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("WrapListener() error = %v, want ErrInvalidToken", err)
		}
		if err := WritePreamble(context.Background(), &partialWriteConn{maximum: 3}, token); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("WritePreamble() error = %v, want ErrInvalidToken", err)
		}
		if _, err := WrapListenerV2(&singleUseListener{}, token); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("WrapListenerV2() error = %v, want ErrInvalidToken", err)
		}
		if err := AuthenticateV2(context.Background(), &partialWriteConn{maximum: 3}, token); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("AuthenticateV2() error = %v, want ErrInvalidToken", err)
		}
	}
	if err := ValidateToken(testToken); err != nil {
		t.Fatalf("ValidateToken(valid) error = %v", err)
	}
	if _, err := WrapListener(nil, testToken); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("WrapListener(nil) error = %v, want ErrAuthentication", err)
	}
	if _, err := WrapListenerV2(nil, testToken); !errors.Is(err, ErrMutualAuthentication) {
		t.Fatalf("WrapListenerV2(nil) error = %v, want ErrMutualAuthentication", err)
	}
	if err := AuthenticateClient(context.Background(), &partialWriteConn{maximum: 3}, testToken, Protocol(255)); !errors.Is(err, ErrMutualAuthentication) {
		t.Fatalf("AuthenticateClient(invalid protocol) error = %v, want ErrMutualAuthentication", err)
	}
}

func writeAll(connection net.Conn, payload []byte) error {
	for len(payload) > 0 {
		count, err := connection.Write(payload)
		if count > 0 {
			payload = payload[count:]
		}
		if err != nil {
			return err
		}
		if count == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}

type singleUseListener struct {
	mu         sync.Mutex
	connection net.Conn
	closed     bool
}

func (listener *singleUseListener) Accept() (net.Conn, error) {
	listener.mu.Lock()
	defer listener.mu.Unlock()
	if listener.closed || listener.connection == nil {
		return nil, net.ErrClosed
	}
	connection := listener.connection
	listener.connection = nil
	return connection, nil
}

func (listener *singleUseListener) Close() error {
	listener.mu.Lock()
	defer listener.mu.Unlock()
	listener.closed = true
	if listener.connection != nil {
		return listener.connection.Close()
	}
	return nil
}

func (*singleUseListener) Addr() net.Addr { return testAddress("listener") }

type deadlineRecordingConn struct {
	net.Conn
	mu            sync.Mutex
	readDeadlines []time.Time
}

func (connection *deadlineRecordingConn) SetReadDeadline(deadline time.Time) error {
	connection.mu.Lock()
	connection.readDeadlines = append(connection.readDeadlines, deadline)
	connection.mu.Unlock()
	return connection.Conn.SetReadDeadline(deadline)
}

func (connection *deadlineRecordingConn) readDeadlineSnapshot() []time.Time {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	return append([]time.Time(nil), connection.readDeadlines...)
}

type partialWriteConn struct {
	mu            sync.Mutex
	buffer        bytes.Buffer
	maximum       int
	writeCalls    int
	writeDeadline time.Time
}

func (*partialWriteConn) Read([]byte) (int, error) { return 0, io.EOF }

func (connection *partialWriteConn) Write(payload []byte) (int, error) {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	connection.writeCalls++
	limit := min(connection.maximum, len(payload))
	return connection.buffer.Write(payload[:limit])
}

func (*partialWriteConn) Close() error                    { return nil }
func (*partialWriteConn) LocalAddr() net.Addr             { return testAddress("local") }
func (*partialWriteConn) RemoteAddr() net.Addr            { return testAddress("remote") }
func (*partialWriteConn) SetDeadline(time.Time) error     { return nil }
func (*partialWriteConn) SetReadDeadline(time.Time) error { return nil }
func (connection *partialWriteConn) SetWriteDeadline(deadline time.Time) error {
	connection.mu.Lock()
	connection.writeDeadline = deadline
	connection.mu.Unlock()
	return nil
}

func (connection *partialWriteConn) Bytes() []byte {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	return append([]byte(nil), connection.buffer.Bytes()...)
}

func (connection *partialWriteConn) writeDeadlineSnapshot() time.Time {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	return connection.writeDeadline
}

type testAddress string

func (testAddress) Network() string        { return "managed-transport-test" }
func (address testAddress) String() string { return string(address) }

var _ net.Listener = (*singleUseListener)(nil)
var _ net.Conn = (*partialWriteConn)(nil)
