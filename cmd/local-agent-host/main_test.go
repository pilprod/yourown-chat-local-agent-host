package main

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"testing"
)

func TestRunHostWaitsForConnectorBeforeListeningAndStopsIt(t *testing.T) {
	events := &eventLog{}
	connectors := &fakeConnectorLifecycle{events: events}
	ctx, cancel := context.WithCancel(context.Background())
	serveStarted := make(chan struct{})

	err := runHost(ctx, connectors, func() error {
		events.add("listen")
		close(serveStarted)
		cancel()
		return http.ErrServerClosed
	}, func(context.Context) error {
		events.add("shutdown")
		return nil
	})
	if err != nil {
		t.Fatalf("runHost() error = %v", err)
	}
	<-serveStarted
	if got, want := events.snapshot(), []string{"start", "listen", "stop", "shutdown"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("lifecycle events = %#v, want %#v", got, want)
	}
}

func TestRunHostDoesNotListenAfterConnectorStartupFailure(t *testing.T) {
	connectors := &fakeConnectorLifecycle{startErr: errors.New("registration rejected"), events: &eventLog{}}
	listened := false
	shutdown := false

	err := runHost(context.Background(), connectors, func() error {
		listened = true
		return nil
	}, func(context.Context) error {
		shutdown = true
		return nil
	})
	if err == nil || !errors.Is(err, connectors.startErr) {
		t.Fatalf("runHost() error = %v", err)
	}
	if listened || shutdown {
		t.Fatalf("startup failure reached listener=%t shutdown=%t", listened, shutdown)
	}
}

func TestRunHostPreservesLocalOnlyLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	listened := false
	shutdown := false
	err := runHost(ctx, nil, func() error {
		listened = true
		cancel()
		return http.ErrServerClosed
	}, func(context.Context) error {
		shutdown = true
		return nil
	})
	if err != nil {
		t.Fatalf("runHost() error = %v", err)
	}
	if !listened || !shutdown {
		t.Fatalf("local-only lifecycle listener=%t shutdown=%t", listened, shutdown)
	}
}

type fakeConnectorLifecycle struct {
	events   *eventLog
	startErr error
}

func (connector *fakeConnectorLifecycle) Start(context.Context) error {
	connector.events.add("start")
	return connector.startErr
}

func (connector *fakeConnectorLifecycle) Stop(context.Context) error {
	connector.events.add("stop")
	return nil
}

func (*fakeConnectorLifecycle) Runtimes() []string { return []string{"codex"} }

type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (log *eventLog) add(event string) {
	log.mu.Lock()
	log.events = append(log.events, event)
	log.mu.Unlock()
}

func (log *eventLog) snapshot() []string {
	log.mu.Lock()
	defer log.mu.Unlock()
	return append([]string(nil), log.events...)
}
