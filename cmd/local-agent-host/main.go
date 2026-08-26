package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/bridge"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/outbound"
)

const (
	connectorStartupTimeout = 30 * time.Second
	shutdownTimeout         = 15 * time.Second
)

type connectorLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
	Runtimes() []string
}

func main() {
	cfg, err := bridge.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	connectorConfig, err := outbound.LoadConfig(cfg.InstanceID)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	server, err := bridge.NewServer(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	var connectors connectorLifecycle
	if connectorConfig != nil {
		connectors, err = outbound.NewGroup(*connectorConfig, server.InternalHandler(), server.AvailableRuntimes())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}

	httpServer := &http.Server{
		Addr:              cfg.ListenAddress,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	serve := func() error {
		slog.Info("local agent host listening", "address", cfg.ListenAddress, "workspace", cfg.Workspace)
		return httpServer.ListenAndServe()
	}
	if err := runHost(ctx, connectors, serve, httpServer.Shutdown); err != nil {
		slog.Error("local agent host shutdown failed", "error", err)
		os.Exit(1)
	}
}

func runHost(ctx context.Context, connectors connectorLifecycle, serve func() error, shutdown func(context.Context) error) error {
	if connectors != nil {
		startupCtx, cancel := context.WithTimeout(ctx, connectorStartupTimeout)
		err := connectors.Start(startupCtx)
		cancel()
		if err != nil {
			return fmt.Errorf("start outbound agent connectors: %w", err)
		}
		slog.Info("outbound agent connectors ready", "runtimes", connectors.Runtimes())
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- serve()
	}()

	var serveErr error
	select {
	case <-ctx.Done():
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = fmt.Errorf("local agent host stopped: %w", err)
		}
	}

	var connectorErr error
	if connectors != nil {
		connectorStopCtx, cancelConnectors := context.WithTimeout(context.Background(), shutdownTimeout)
		connectorErr = connectors.Stop(connectorStopCtx)
		cancelConnectors()
	}
	shutdownCtx, cancelServer := context.WithTimeout(context.Background(), shutdownTimeout)
	shutdownErr := shutdown(shutdownCtx)
	cancelServer()
	return errors.Join(serveErr, shutdownErr, connectorErr)
}
