package managedruntime

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/substrateclient"
)

const (
	nativeEgressHeaderLimit = 16 << 10
	nativeEgressDialTimeout = 30 * time.Second
)

type nativeActorEgressProxy struct {
	server   *http.Server
	listener net.Listener
	proxyURL string
	done     chan struct{}

	mu          sync.Mutex
	connections map[net.Conn]struct{}
	closeOnce   sync.Once
	closeErr    error
}

func startNativeActorEgressProxy(
	ctx context.Context,
	slotID string,
	identity substrateclient.ActorEgressIdentity,
	dialer substrateclient.ActorEgressDialer,
) (*nativeActorEgressProxy, error) {
	if ctx == nil || !slotIDPattern.MatchString(slotID) || dialer == nil ||
		!objectNamePattern.MatchString(identity.Atespace) || !objectNamePattern.MatchString(identity.Name) || identity.UID == "" {
		return nil, fmt.Errorf("managed native Actor egress proxy configuration is invalid")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return nil, fmt.Errorf("generate managed native Actor egress proxy credential")
	}
	secret := hex.EncodeToString(secretBytes)
	for index := range secretBytes {
		secretBytes[index] = 0
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen for managed native Actor egress proxy")
	}
	expectedAuthorization := "Basic " + base64.StdEncoding.EncodeToString([]byte("actor:"+secret))
	endpoint := &url.URL{
		Scheme: "http",
		User:   url.UserPassword("actor", secret),
		Host:   listener.Addr().String(),
	}
	proxy := &nativeActorEgressProxy{
		listener:    listener,
		proxyURL:    endpoint.String(),
		done:        make(chan struct{}),
		connections: make(map[net.Conn]struct{}),
	}
	proxy.server = &http.Server{
		Handler: http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			proxy.serveConnect(response, request, slotID, identity, expectedAuthorization, dialer)
		}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    nativeEgressHeaderLimit,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go func() {
		_ = proxy.server.Serve(listener)
		close(proxy.done)
	}()
	return proxy, nil
}

func (proxy *nativeActorEgressProxy) URL() string {
	if proxy == nil {
		return ""
	}
	return proxy.proxyURL
}

func (proxy *nativeActorEgressProxy) serveConnect(
	response http.ResponseWriter,
	request *http.Request,
	slotID string,
	identity substrateclient.ActorEgressIdentity,
	expectedAuthorization string,
	dialer substrateclient.ActorEgressDialer,
) {
	if request == nil || request.Method != http.MethodConnect {
		http.Error(response, "proxy request is unsupported", http.StatusMethodNotAllowed)
		return
	}
	providedAuthorization := request.Header.Get("Proxy-Authorization")
	if subtle.ConstantTimeCompare([]byte(providedAuthorization), []byte(expectedAuthorization)) != 1 {
		response.Header().Set("Proxy-Authenticate", `Basic realm="managed-actor-egress"`)
		http.Error(response, "proxy authentication is required", http.StatusProxyAuthRequired)
		return
	}
	destination, err := canonicalNativeEgressDestination(request.Host)
	if err != nil {
		http.Error(response, "proxy destination is unavailable", http.StatusBadGateway)
		return
	}
	// A CONNECT caller may cancel a speculative or redundant tunnel while the
	// protocol-v3 Open/OpenAck exchange is already in flight. Propagating that
	// cancellation into DialActorEgress fences the entire managed provider
	// generation because the outcome of a queued Open is ambiguous. Preserve
	// request-scoped values, but give the shared-session handshake its own
	// bounded lifetime.
	dialContext, cancelDial := nativeActorEgressDialContext(request.Context())
	upstream, err := dialer.DialActorEgress(dialContext, slotID, identity, destination)
	cancelDial()
	if err != nil || upstream == nil {
		if upstream != nil {
			_ = upstream.Close()
		}
		http.Error(response, "proxy tunnel is unavailable", http.StatusBadGateway)
		return
	}

	hijacker, ok := response.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(response, "proxy tunnel is unavailable", http.StatusInternalServerError)
		return
	}
	downstream, buffered, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	proxy.track(downstream, upstream)
	defer proxy.untrack(downstream, upstream)
	defer downstream.Close()
	defer upstream.Close()
	if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err := buffered.Flush(); err != nil {
		return
	}
	if buffered.Reader.Buffered() > 0 {
		if _, err := io.CopyN(upstream, buffered.Reader, int64(buffered.Reader.Buffered())); err != nil {
			return
		}
	}
	proxyNativeEgress(downstream, upstream)
}

func nativeActorEgressDialContext(requestContext context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(requestContext), nativeEgressDialTimeout)
}

func canonicalNativeEgressDestination(requested string) (string, error) {
	if len(requested) == 0 || len(requested) > 512 || strings.TrimSpace(requested) != requested {
		return "", ErrActorRuntimeUnavailable
	}
	host, port, err := net.SplitHostPort(requested)
	if err != nil || host == "" {
		return "", ErrActorRuntimeUnavailable
	}
	parsedPort, err := strconv.ParseUint(port, 10, 16)
	if err != nil || parsedPort == 0 {
		return "", ErrActorRuntimeUnavailable
	}
	if parsed := net.ParseIP(host); parsed != nil {
		return net.JoinHostPort(parsed.String(), strconv.FormatUint(parsedPort, 10)), nil
	}
	if !validNativeEgressDNSName(host) {
		return "", ErrActorRuntimeUnavailable
	}
	return net.JoinHostPort(strings.ToLower(host), strconv.FormatUint(parsedPort, 10)), nil
}

func validNativeEgressDNSName(value string) bool {
	if len(value) == 0 || len(value) > 253 || strings.HasSuffix(value, ".") {
		return false
	}
	for _, label := range strings.Split(value, ".") {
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

func proxyNativeEgress(left, right net.Conn) {
	done := make(chan struct{}, 2)
	copyDirection := func(destination, source net.Conn) {
		_, _ = io.Copy(destination, source)
		if writer, ok := destination.(interface{ CloseWrite() error }); ok {
			_ = writer.CloseWrite()
		}
		done <- struct{}{}
	}
	go copyDirection(left, right)
	go copyDirection(right, left)
	<-done
	<-done
}

func (proxy *nativeActorEgressProxy) track(connections ...net.Conn) {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	for _, connection := range connections {
		if connection != nil {
			proxy.connections[connection] = struct{}{}
		}
	}
}

func (proxy *nativeActorEgressProxy) untrack(connections ...net.Conn) {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	for _, connection := range connections {
		delete(proxy.connections, connection)
	}
}

func (proxy *nativeActorEgressProxy) Close(_ context.Context) error {
	if proxy == nil {
		return nil
	}
	proxy.closeOnce.Do(func() {
		_ = proxy.listener.Close()
		proxy.mu.Lock()
		connections := make([]net.Conn, 0, len(proxy.connections))
		for connection := range proxy.connections {
			connections = append(connections, connection)
		}
		proxy.mu.Unlock()
		for _, connection := range connections {
			_ = connection.Close()
		}
		if err := proxy.server.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			proxy.closeErr = fmt.Errorf("stop managed native Actor egress proxy")
			return
		}
		<-proxy.done
	})
	return proxy.closeErr
}
