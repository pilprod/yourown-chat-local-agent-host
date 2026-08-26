package outbound

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	basetransport "github.com/pilprod/yourown-chat-local-agent-host/internal/transport"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/transport/reversehttps"
)

const rollbackTimeout = 10 * time.Second

// Group owns one connector for each runtime actually available in the bridge
// process. All connectors share a SlotIdentity but register distinct runtimes.
type Group struct {
	connectors []basetransport.Connector
	runtimes   []string
}

// NewGroup constructs connectors using the default standard-library HTTPS
// client. handler must be bridge.Server.InternalHandler, never its network
// handler.
func NewGroup(config Config, handler http.Handler, availableRuntimes []string) (*Group, error) {
	return newGroup(config, handler, availableRuntimes, nil)
}

func newGroup(config Config, handler http.Handler, availableRuntimes []string, client reversehttps.HTTPClient) (*Group, error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	if handler == nil {
		return nil, errors.New("internal bridge handler is required")
	}
	if len(availableRuntimes) == 0 {
		return nil, errors.New("at least one available runtime is required")
	}
	tokenSource, err := reversehttps.NewFileTokenSource(config.TokenFile)
	if err != nil {
		return nil, err
	}

	runtimes := slices.Clone(availableRuntimes)
	slices.Sort(runtimes)
	runtimes = slices.Compact(runtimes)
	group := &Group{
		connectors: make([]basetransport.Connector, 0, len(runtimes)),
		runtimes:   slices.Clone(runtimes),
	}
	for _, name := range runtimes {
		runtime, err := parseRuntime(name)
		if err != nil {
			return nil, err
		}
		factory, err := reversehttps.NewTransport(reversehttps.Config{
			Runtime:        runtime,
			MaxConcurrency: config.MaxConcurrency,
			Handler:        handler,
			TokenSource:    tokenSource,
			HTTPClient:     client,
		})
		if err != nil {
			return nil, err
		}
		connector, err := factory.NewConnector(config.Connector)
		if err != nil {
			return nil, err
		}
		group.connectors = append(group.connectors, connector)
	}
	return group, nil
}

func parseRuntime(name string) (reversehttps.Runtime, error) {
	switch name {
	case string(reversehttps.RuntimeCodex):
		return reversehttps.RuntimeCodex, nil
	case string(reversehttps.RuntimeClaude):
		return reversehttps.RuntimeClaude, nil
	default:
		return "", fmt.Errorf("bridge reported unsupported runtime %q", name)
	}
}

// Runtimes returns the immutable logical runtime set owned by this group.
func (group *Group) Runtimes() []string {
	if group == nil {
		return nil
	}
	return slices.Clone(group.runtimes)
}

// Start starts connectors sequentially and returns only when every runtime is
// registered and ready. A partial startup is rolled back before returning.
func (group *Group) Start(ctx context.Context) error {
	if group == nil {
		return nil
	}
	for index, connector := range group.connectors {
		if err := connector.Start(ctx); err != nil {
			rollbackCtx, cancel := context.WithTimeout(context.Background(), rollbackTimeout)
			rollbackErr := stopConnectors(rollbackCtx, group.connectors[:index+1])
			cancel()
			return errors.Join(fmt.Errorf("start %s connector: %w", group.runtimes[index], err), rollbackErr)
		}
	}
	return nil
}

// Stop stops every connector in reverse startup order. It is idempotent.
func (group *Group) Stop(ctx context.Context) error {
	if group == nil {
		return nil
	}
	return stopConnectors(ctx, group.connectors)
}

func stopConnectors(ctx context.Context, connectors []basetransport.Connector) error {
	var result error
	for index := len(connectors) - 1; index >= 0; index-- {
		result = errors.Join(result, connectors[index].Stop(ctx))
	}
	return result
}
