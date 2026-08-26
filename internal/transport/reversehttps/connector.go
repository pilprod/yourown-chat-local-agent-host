package reversehttps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"sync"
	"time"

	basetransport "github.com/pilprod/yourown-chat-local-agent-host/internal/transport"
)

const (
	connectTimeout  = 30 * time.Second
	completeTimeout = 30 * time.Second
	pollGracePeriod = 5 * time.Second
)

var (
	errConnectorRunning = errors.New("reverse HTTPS connector is already running")
	errConnectorStopped = errors.New("reverse HTTPS connector stopped before becoming ready")
)

type failureKind uint8

const (
	failureTransient failureKind = iota + 1
	failureFenced
	failureFatal
)

type connectorFailure struct {
	kind    failureKind
	message string
}

func (failure *connectorFailure) Error() string { return failure.message }

func newFailure(kind failureKind, message string) error {
	return &connectorFailure{kind: kind, message: message}
}

func classifyFailure(err error) failureKind {
	var failure *connectorFailure
	if errors.As(err, &failure) {
		return failure.kind
	}
	return failureFatal
}

type session struct {
	id          string
	generation  int64
	pollTimeout time.Duration
}

type inFlightRequest struct {
	cancel context.CancelFunc

	mu         sync.Mutex
	cancelled  bool
	completion bool
}

func (request *inFlightRequest) cancelIfPending() {
	request.mu.Lock()
	if !request.completion {
		request.cancelled = true
		request.cancel()
	}
	request.mu.Unlock()
}

func (request *inFlightRequest) completionWins() bool {
	request.mu.Lock()
	defer request.mu.Unlock()
	if request.cancelled {
		return false
	}
	request.completion = true
	return true
}

type connector struct {
	config         basetransport.ConnectorConfig
	endpoint       *url.URL
	runtime        Runtime
	maxConcurrency int
	handler        http.Handler
	tokenSource    TokenSource
	httpClient     HTTPClient
	backoffMin     time.Duration
	backoffMax     time.Duration

	mu                sync.Mutex
	status            basetransport.ConnectorStatus
	lifecycle         uint64
	cancel            context.CancelFunc
	done              chan struct{}
	activeSessionID   string
	activeGeneration  int64
	activeSessionStop context.CancelFunc
	inFlight          map[[sha256.Size]byte]*inFlightRequest
	remembered        map[[sha256.Size]byte]struct{}
	dispatches        sync.WaitGroup
}

var _ basetransport.Connector = (*connector)(nil)

func newConnector(factory *Transport, config basetransport.ConnectorConfig, endpoint *url.URL) *connector {
	return &connector{
		config:         config,
		endpoint:       endpoint,
		runtime:        factory.runtime,
		maxConcurrency: factory.maxConcurrency,
		handler:        factory.handler,
		tokenSource:    factory.tokenSource,
		httpClient:     factory.httpClient,
		backoffMin:     factory.backoffMin,
		backoffMax:     factory.backoffMax,
		status: basetransport.ConnectorStatus{
			State:     basetransport.StateStopped,
			ChangedAt: time.Now().UTC(),
		},
		inFlight:   make(map[[sha256.Size]byte]*inFlightRequest),
		remembered: make(map[[sha256.Size]byte]struct{}),
	}
}

// Start implements transport.Connector. It returns only after registration
// succeeds and the slot is ready for broker routing.
func (connector *connector) Start(ctx context.Context) error {
	if ctx == nil {
		return errors.New("start context is required")
	}

	connector.mu.Lock()
	if connector.status.State != basetransport.StateStopped && connector.status.State != basetransport.StateFailed {
		connector.mu.Unlock()
		return errConnectorRunning
	}
	connector.transitionLocked(basetransport.StateStarting)
	connector.lifecycle++
	lifecycle := connector.lifecycle
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	ready := make(chan error, 1)
	connector.cancel = cancel
	connector.done = done
	connector.activeSessionID = ""
	connector.activeGeneration = 0
	connector.activeSessionStop = nil
	connector.inFlight = make(map[[sha256.Size]byte]*inFlightRequest)
	connector.remembered = make(map[[sha256.Size]byte]struct{})
	connector.mu.Unlock()

	go connector.runLifecycle(lifecycle, runCtx, ctx, ready, done)

	select {
	case err := <-ready:
		return err
	case <-ctx.Done():
		cancel()
		return ctx.Err()
	}
}

// Stop implements transport.Connector. It is idempotent and waits for the
// poll loop plus all cancellable local dispatch ownership to be released.
func (connector *connector) Stop(ctx context.Context) error {
	if ctx == nil {
		return errors.New("stop context is required")
	}

	connector.mu.Lock()
	if connector.status.State == basetransport.StateStopped {
		connector.mu.Unlock()
		return nil
	}
	if connector.status.State != basetransport.StateStopping {
		connector.transitionLocked(basetransport.StateStopping)
	}
	cancel := connector.cancel
	done := connector.done
	connector.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	connector.mu.Lock()
	if connector.status.State == basetransport.StateStopping {
		connector.transitionLocked(basetransport.StateStopped)
	}
	connector.mu.Unlock()
	return nil
}

// Status implements transport.Connector.
func (connector *connector) Status() basetransport.ConnectorStatus {
	connector.mu.Lock()
	defer connector.mu.Unlock()
	return connector.status
}

func (connector *connector) runLifecycle(lifecycle uint64, runCtx, startupCtx context.Context, ready chan<- error, done chan struct{}) {
	readySent := false
	defer func() {
		connector.clearActiveSession()
		connector.dispatches.Wait()
		connector.mu.Lock()
		if connector.lifecycle == lifecycle {
			switch connector.status.State {
			case basetransport.StateStopping:
				connector.transitionLocked(basetransport.StateStopped)
			case basetransport.StateStarting, basetransport.StateReady, basetransport.StateReconnecting:
				connector.transitionLocked(basetransport.StateFailed)
			}
		}
		connector.mu.Unlock()
		if !readySent {
			ready <- errConnectorStopped
		}
		close(done)
	}()

	initialCtx, cancelInitial := context.WithCancel(runCtx)
	stopStartupCancellation := context.AfterFunc(startupCtx, cancelInitial)
	initialSession, err := connector.connect(initialCtx, 0)
	stopStartupCancellation()
	cancelInitial()
	if err != nil {
		connector.markStartupFailed()
		if runCtx.Err() != nil {
			ready <- errConnectorStopped
		} else if startupCtx.Err() != nil {
			ready <- startupCtx.Err()
		} else {
			ready <- err
		}
		readySent = true
		return
	}

	sessionCtx, sessionCancel := context.WithCancel(runCtx)
	if !connector.activateSession(initialSession, sessionCancel) {
		sessionCancel()
		ready <- errConnectorStopped
		readySent = true
		return
	}
	connector.mu.Lock()
	if connector.status.State != basetransport.StateStarting {
		connector.mu.Unlock()
		sessionCancel()
		ready <- errConnectorStopped
		readySent = true
		return
	}
	connector.transitionLocked(basetransport.StateReady)
	connector.mu.Unlock()
	ready <- nil
	readySent = true

	connector.run(runCtx, sessionCtx, sessionCancel, initialSession)
}

func (connector *connector) run(runCtx, sessionCtx context.Context, sessionCancel context.CancelFunc, current session) {
	backoff := connector.backoffMin
	for runCtx.Err() == nil {
		frame, err := connector.poll(runCtx, current)
		if err == nil {
			connector.markReady()
			backoff = connector.backoffMin
			if frame != nil {
				connector.handleFrame(sessionCtx, current, *frame)
			}
			continue
		}

		switch classifyFailure(err) {
		case failureTransient:
			connector.markReconnecting()
			if !waitForBackoff(runCtx, backoff) {
				return
			}
			backoff = nextBackoff(backoff, connector.backoffMax)
		case failureFenced:
			connector.markReconnecting()
			sessionCancel()
			connector.clearActiveSessionIf(current)
			if !waitForBackoff(runCtx, backoff) {
				return
			}
			backoff = nextBackoff(backoff, connector.backoffMax)

			next, connectErr := connector.reconnect(runCtx, current.generation, &backoff)
			if connectErr != nil {
				return
			}
			current = next
			sessionCtx, sessionCancel = context.WithCancel(runCtx)
			if !connector.activateSession(current, sessionCancel) {
				sessionCancel()
				return
			}
			connector.markReady()
			backoff = connector.backoffMin
		case failureFatal:
			return
		}
	}
}

func (connector *connector) reconnect(ctx context.Context, previousGeneration int64, backoff *time.Duration) (session, error) {
	for ctx.Err() == nil {
		attemptCtx, cancel := context.WithTimeout(ctx, connectTimeout)
		next, err := connector.connect(attemptCtx, previousGeneration)
		cancel()
		if err == nil {
			return next, nil
		}
		if classifyFailure(err) == failureFatal {
			return session{}, err
		}
		if !waitForBackoff(ctx, *backoff) {
			return session{}, ctx.Err()
		}
		*backoff = nextBackoff(*backoff, connector.backoffMax)
	}
	return session{}, ctx.Err()
}

func (connector *connector) connect(ctx context.Context, previousGeneration int64) (session, error) {
	payload := connectRequest{
		ProtocolVersion: protocolVersion,
		DeviceID:        connector.config.Identity.Device.ID.String(),
		SlotID:          connector.config.Identity.ID.String(),
		Runtime:         connector.runtime,
		MaxConcurrency:  connector.maxConcurrency,
		AllowedPaths:    connector.runtime.allowedPaths(),
	}
	response, err := connector.post(ctx, connectPath, payload)
	if err != nil {
		return session{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return session{}, failureForStatus(response.StatusCode)
	}
	var body connectResponse
	if err := decodeJSON(response, &body); err != nil {
		return session{}, newFailure(failureFatal, "connect response is invalid")
	}
	if err := body.validate(previousGeneration); err != nil {
		return session{}, newFailure(failureFatal, "connect response is invalid")
	}
	return session{
		id:          body.SessionID,
		generation:  body.Generation,
		pollTimeout: time.Duration(body.PollTimeoutMS) * time.Millisecond,
	}, nil
}

func (connector *connector) poll(ctx context.Context, current session) (*pollFrame, error) {
	pollCtx, cancel := context.WithTimeout(ctx, current.pollTimeout+pollGracePeriod)
	defer cancel()
	response, err := connector.post(pollCtx, pollPath, pollRequest{SessionID: current.id, Generation: current.generation})
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	switch response.StatusCode {
	case http.StatusNoContent:
		if err := requireEmptyBody(response.Body); err != nil {
			return nil, newFailure(failureFatal, "heartbeat response is invalid")
		}
		return nil, nil
	case http.StatusOK:
		var frame pollFrame
		if err := decodeJSON(response, &frame); err != nil {
			return nil, newFailure(failureFatal, "poll response is invalid")
		}
		if err := connector.validateFrame(&frame); err != nil {
			return nil, newFailure(failureFatal, "poll response is invalid")
		}
		return &frame, nil
	default:
		return nil, failureForStatus(response.StatusCode)
	}
}

func (connector *connector) post(ctx context.Context, endpointPath string, payload any) (*http.Response, error) {
	encoded, err := encodeJSON(payload)
	if err != nil {
		return nil, newFailure(failureFatal, "protocol request is invalid")
	}
	token, err := connector.tokenSource.Token(ctx)
	if err != nil || validateToken(token) != nil {
		return nil, newFailure(failureFatal, "connector authentication is unavailable")
	}
	target := connector.endpointURL(endpointPath)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(encoded))
	if err != nil {
		return nil, newFailure(failureFatal, "protocol request cannot be created")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")

	response, err := connector.httpClient.Do(request)
	if err != nil || response == nil || response.Body == nil {
		return nil, newFailure(failureTransient, "cluster connection is unavailable")
	}
	return response, nil
}

func (connector *connector) endpointURL(suffix string) *url.URL {
	target := *connector.endpoint
	target.Path = path.Join("/", connector.endpoint.Path, suffix)
	target.RawPath = ""
	return &target
}

func failureForStatus(status int) error {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return newFailure(failureFatal, "connector authentication was rejected")
	case status == http.StatusConflict || status == http.StatusNotFound:
		return newFailure(failureFenced, "connector session was fenced")
	case status == http.StatusRequestTimeout || status == http.StatusTooEarly || status == http.StatusTooManyRequests || status >= 500:
		return newFailure(failureTransient, "cluster connection is temporarily unavailable")
	default:
		return newFailure(failureFatal, "cluster returned an invalid protocol status")
	}
}

func requireEmptyBody(body io.Reader) error {
	contents, err := io.ReadAll(io.LimitReader(body, 2))
	if err != nil || len(contents) != 0 {
		return errors.New("response body must be empty")
	}
	return nil
}

func (connector *connector) validateFrame(frame *pollFrame) error {
	if err := validateOpaqueID(frame.RequestID); err != nil {
		return err
	}
	switch frame.Type {
	case "cancel":
		if frame.Method != "" || frame.Path != "" || len(frame.Headers) != 0 || len(frame.Body) != 0 || frame.DeadlineUnixMilli != 0 {
			return errors.New("cancel frame contains request fields")
		}
		return nil
	case "request":
	default:
		return errors.New("frame type is invalid")
	}

	allowed := connector.runtime.allowedPaths()
	switch {
	case frame.Method == http.MethodPost && frame.Path == allowed[0]:
	case frame.Method == http.MethodGet && frame.Path == allowed[1] && len(frame.Body) == 0:
	default:
		return errors.New("local request route is not allowed")
	}
	if len(frame.Body) > maxPayloadBytes {
		return errors.New("local request body exceeds the size limit")
	}
	headers, err := validateRequestHeaders(frame.Headers)
	if err != nil {
		return err
	}
	frame.Headers = headers
	if frame.DeadlineUnixMilli <= 0 {
		return errors.New("local request deadline is required")
	}
	deadline := time.UnixMilli(frame.DeadlineUnixMilli)
	now := time.Now()
	if !deadline.After(now) || deadline.After(now.Add(maxLocalTimeout)) {
		return errors.New("local request deadline is outside the allowed window")
	}
	return nil
}

func (connector *connector) handleFrame(sessionCtx context.Context, current session, frame pollFrame) {
	identifier := sha256.Sum256([]byte(frame.RequestID))
	if frame.Type == "cancel" {
		connector.mu.Lock()
		request := connector.inFlight[identifier]
		connector.mu.Unlock()
		if request != nil {
			request.cancelIfPending()
		}
		return
	}

	connector.mu.Lock()
	if _, duplicate := connector.remembered[identifier]; duplicate {
		connector.mu.Unlock()
		return
	}
	if len(connector.remembered) >= maxRememberedIDs {
		connector.mu.Unlock()
		connector.dispatches.Add(1)
		go func() {
			defer connector.dispatches.Done()
			connector.completeSynthetic(sessionCtx, current, frame.RequestID, http.StatusServiceUnavailable)
		}()
		return
	}
	connector.remembered[identifier] = struct{}{}
	if len(connector.inFlight) >= connector.maxConcurrency {
		connector.mu.Unlock()
		connector.dispatches.Add(1)
		go func() {
			defer connector.dispatches.Done()
			connector.completeSynthetic(sessionCtx, current, frame.RequestID, http.StatusServiceUnavailable)
		}()
		return
	}
	requestCtx, cancel := context.WithDeadline(sessionCtx, time.UnixMilli(frame.DeadlineUnixMilli))
	request := &inFlightRequest{cancel: cancel}
	connector.inFlight[identifier] = request
	connector.dispatches.Add(1)
	connector.mu.Unlock()

	go connector.invoke(sessionCtx, requestCtx, current, identifier, request, frame)
}

func (connector *connector) invoke(sessionCtx, requestCtx context.Context, current session, identifier [sha256.Size]byte, inFlight *inFlightRequest, frame pollFrame) {
	defer func() {
		connector.dispatches.Done()
		inFlight.cancel()
		connector.mu.Lock()
		delete(connector.inFlight, identifier)
		connector.mu.Unlock()
	}()

	request, err := http.NewRequestWithContext(requestCtx, frame.Method, "http://local.invalid"+frame.Path, bytes.NewReader(frame.Body))
	if err != nil {
		if inFlight.completionWins() {
			connector.completeSynthetic(sessionCtx, current, frame.RequestID, http.StatusBadGateway)
		}
		return
	}
	request.Header = frame.Headers.Clone()
	writer := newBoundedResponseWriter()
	panicked := true
	func() {
		defer func() { _ = recover() }()
		connector.handler.ServeHTTP(writer, request)
		panicked = false
	}()
	if !inFlight.completionWins() {
		return
	}
	if panicked {
		connector.completeSynthetic(sessionCtx, current, frame.RequestID, http.StatusInternalServerError)
		return
	}
	status, headers, body, err := writer.result()
	if err != nil {
		connector.completeSynthetic(sessionCtx, current, frame.RequestID, http.StatusBadGateway)
		return
	}
	connector.complete(sessionCtx, current, completeRequest{
		SessionID:  current.id,
		Generation: current.generation,
		RequestID:  frame.RequestID,
		StatusCode: status,
		Headers:    headers,
		Body:       body,
	})
}

func (connector *connector) completeSynthetic(ctx context.Context, current session, requestID string, status int) {
	connector.complete(ctx, current, completeRequest{
		SessionID:  current.id,
		Generation: current.generation,
		RequestID:  requestID,
		StatusCode: status,
		Headers:    make(http.Header),
		Body:       []byte{},
	})
}

func (connector *connector) complete(ctx context.Context, current session, payload completeRequest) {
	if !connector.sessionIsActive(current) {
		return
	}
	completeCtx, cancel := context.WithTimeout(ctx, completeTimeout)
	defer cancel()
	response, err := connector.post(completeCtx, completePath, payload)
	if err != nil {
		return
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNoContent {
		_ = requireEmptyBody(response.Body)
	}
	// Completion is deliberately attempted exactly once. Any transport error or
	// non-204 status is ambiguous and must not cause local redispatch or retry.
}

func (connector *connector) activateSession(current session, cancel context.CancelFunc) bool {
	connector.mu.Lock()
	defer connector.mu.Unlock()
	if connector.status.State == basetransport.StateStopping || connector.status.State == basetransport.StateStopped {
		return false
	}
	connector.activeSessionID = current.id
	connector.activeGeneration = current.generation
	connector.activeSessionStop = cancel
	return true
}

func (connector *connector) clearActiveSessionIf(current session) {
	connector.mu.Lock()
	if connector.activeSessionID == current.id && connector.activeGeneration == current.generation {
		connector.activeSessionID = ""
		connector.activeGeneration = 0
		connector.activeSessionStop = nil
	}
	connector.mu.Unlock()
}

func (connector *connector) clearActiveSession() {
	connector.mu.Lock()
	cancel := connector.activeSessionStop
	connector.activeSessionID = ""
	connector.activeGeneration = 0
	connector.activeSessionStop = nil
	connector.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (connector *connector) sessionIsActive(current session) bool {
	connector.mu.Lock()
	defer connector.mu.Unlock()
	return connector.activeSessionID == current.id && connector.activeGeneration == current.generation &&
		connector.status.State != basetransport.StateStopping && connector.status.State != basetransport.StateStopped
}

func (connector *connector) markReconnecting() {
	connector.mu.Lock()
	if connector.status.State == basetransport.StateReady {
		connector.transitionLocked(basetransport.StateReconnecting)
	}
	connector.mu.Unlock()
}

func (connector *connector) markStartupFailed() {
	connector.mu.Lock()
	if connector.status.State == basetransport.StateStarting {
		connector.transitionLocked(basetransport.StateFailed)
	}
	connector.mu.Unlock()
}

func (connector *connector) markReady() {
	connector.mu.Lock()
	if connector.status.State == basetransport.StateReconnecting {
		connector.transitionLocked(basetransport.StateReady)
	}
	connector.mu.Unlock()
}

func (connector *connector) transitionLocked(next basetransport.ConnectorState) {
	if connector.status.State == next {
		return
	}
	if !connector.status.State.CanTransitionTo(next) {
		return
	}
	connector.status = basetransport.ConnectorStatus{State: next, ChangedAt: time.Now().UTC()}
}

func waitForBackoff(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func nextBackoff(current, maximum time.Duration) time.Duration {
	if current >= maximum/2 {
		return maximum
	}
	return current * 2
}
