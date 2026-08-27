// Package managedtransport authenticates local managed-runtime connections
// before an HTTP/2 or h2c server can observe any application bytes.
package managedtransport

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"net"
	"regexp"
	"sync"
	"time"
)

const (
	authenticationTimeout = 2 * time.Second
	preamblePrefix        = "KAGENT-MANAGED-RUNTIME/1 "
	preambleSuffix        = "\n"
)

var (
	tokenPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

	// ErrInvalidToken reports a malformed locally configured runtime token
	// without reflecting the token value.
	ErrInvalidToken = errors.New("managed runtime transport token is invalid")
	// ErrAuthentication reports a missing, malformed, or incorrect preamble.
	// The underlying transport error is deliberately not exposed.
	ErrAuthentication = errors.New("managed runtime transport authentication failed")
	// ErrPreambleWrite reports a local preamble transport failure without
	// exposing the token or the underlying connection details.
	ErrPreambleWrite = errors.New("managed runtime transport preamble write failed")
)

// ValidateToken enforces the exact lowercase 256-bit hexadecimal token form.
func ValidateToken(token string) error {
	if !tokenPattern.MatchString(token) {
		return ErrInvalidToken
	}
	return nil
}

// WrapListener returns a listener whose accepted connections consume and
// authenticate one fixed-size preamble on their first non-empty Read. Invalid
// preambles close the connection before any bytes reach the HTTP/h2c server.
func WrapListener(listener net.Listener, token string) (net.Listener, error) {
	if listener == nil {
		return nil, ErrAuthentication
	}
	if err := ValidateToken(token); err != nil {
		return nil, err
	}
	return &authenticatedListener{
		Listener: listener,
		expected: preamble(token),
	}, nil
}

// WritePreamble writes the complete managed-runtime authentication preamble.
// It handles partial writes, observes ctx cancellation, and clears the
// temporary write deadline before returning.
func WritePreamble(ctx context.Context, connection net.Conn, token string) (result error) {
	if err := ValidateToken(token); err != nil {
		return err
	}
	if ctx == nil || connection == nil {
		return ErrPreambleWrite
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	deadline := time.Now().Add(authenticationTimeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	if err := connection.SetWriteDeadline(deadline); err != nil {
		return ErrPreambleWrite
	}

	cancelDeadlineDone := make(chan struct{})
	stopCancelDeadline := context.AfterFunc(ctx, func() {
		_ = connection.SetWriteDeadline(time.Now())
		close(cancelDeadlineDone)
	})
	payload := preamble(token)
	defer func() {
		zeroBytes(payload)
		if !stopCancelDeadline() {
			<-cancelDeadlineDone
		}
		if err := connection.SetWriteDeadline(time.Time{}); err != nil && result == nil {
			result = ErrPreambleWrite
		}
	}()

	for written := 0; written < len(payload); {
		if err := ctx.Err(); err != nil {
			return err
		}
		count, err := connection.Write(payload[written:])
		if count < 0 || count > len(payload)-written {
			return ErrPreambleWrite
		}
		written += count
		if err != nil {
			if contextErr := ctx.Err(); contextErr != nil {
				return contextErr
			}
			return ErrPreambleWrite
		}
		if count == 0 {
			return ErrPreambleWrite
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

type authenticatedListener struct {
	net.Listener
	expected []byte
}

func (listener *authenticatedListener) Accept() (net.Conn, error) {
	connection, err := listener.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if connection == nil {
		return nil, ErrAuthentication
	}
	return &authenticatedConn{Conn: connection, expected: listener.expected}, nil
}

type authenticationState uint8

const (
	authenticationPending authenticationState = iota
	authenticationAccepted
	authenticationRejected
)

type authenticatedConn struct {
	net.Conn
	expected []byte

	authMu       sync.Mutex
	state        authenticationState
	readDeadline time.Time
}

func (connection *authenticatedConn) Read(destination []byte) (int, error) {
	if len(destination) == 0 {
		return 0, nil
	}
	if err := connection.authenticate(); err != nil {
		return 0, err
	}
	return connection.Conn.Read(destination)
}

func (connection *authenticatedConn) authenticate() error {
	connection.authMu.Lock()
	defer connection.authMu.Unlock()
	switch connection.state {
	case authenticationAccepted:
		return nil
	case authenticationRejected:
		return ErrAuthentication
	}

	authenticationDeadline := time.Now().Add(authenticationTimeout)
	if !connection.readDeadline.IsZero() && connection.readDeadline.Before(authenticationDeadline) {
		authenticationDeadline = connection.readDeadline
	}
	if err := connection.Conn.SetReadDeadline(authenticationDeadline); err != nil {
		return connection.reject()
	}
	provided := make([]byte, len(connection.expected))
	_, readErr := io.ReadFull(connection.Conn, provided)
	clearErr := connection.Conn.SetReadDeadline(connection.readDeadline)
	matched := subtle.ConstantTimeCompare(provided, connection.expected)
	zeroBytes(provided)
	if readErr != nil || clearErr != nil || matched != 1 {
		return connection.reject()
	}
	connection.state = authenticationAccepted
	return nil
}

func (connection *authenticatedConn) reject() error {
	connection.state = authenticationRejected
	_ = connection.Conn.Close()
	return ErrAuthentication
}

// SetDeadline preserves an application deadline across the temporary
// authentication deadline installed by the first Read.
func (connection *authenticatedConn) SetDeadline(deadline time.Time) error {
	connection.authMu.Lock()
	defer connection.authMu.Unlock()
	if err := connection.Conn.SetDeadline(deadline); err != nil {
		return err
	}
	connection.readDeadline = deadline
	return nil
}

// SetReadDeadline preserves an application read deadline across the temporary
// authentication deadline installed by the first Read.
func (connection *authenticatedConn) SetReadDeadline(deadline time.Time) error {
	connection.authMu.Lock()
	defer connection.authMu.Unlock()
	if err := connection.Conn.SetReadDeadline(deadline); err != nil {
		return err
	}
	connection.readDeadline = deadline
	return nil
}

func preamble(token string) []byte {
	result := make([]byte, 0, len(preamblePrefix)+len(token)+len(preambleSuffix))
	result = append(result, preamblePrefix...)
	result = append(result, token...)
	result = append(result, preambleSuffix...)
	return result
}

func zeroBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

var _ net.Listener = (*authenticatedListener)(nil)
var _ net.Conn = (*authenticatedConn)(nil)
