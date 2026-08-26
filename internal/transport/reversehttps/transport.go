package reversehttps

import (
	"errors"
	"net/http"
	"time"

	basetransport "github.com/pilprod/yourown-chat-local-agent-host/internal/transport"
)

const maxConnectorConcurrency = 8

// Runtime is the single local coding-agent runtime registered by a connector.
type Runtime string

const (
	// RuntimeCodex registers the local Codex A2A v1 handler.
	RuntimeCodex Runtime = "codex"
	// RuntimeClaude registers the local Claude Code A2A v1 handler.
	RuntimeClaude Runtime = "claude"
)

// Validate checks that runtime has a fixed local route set.
func (runtime Runtime) Validate() error {
	switch runtime {
	case RuntimeCodex, RuntimeClaude:
		return nil
	default:
		return errors.New("runtime must be codex or claude")
	}
}

func (runtime Runtime) allowedPaths() []string {
	base := "/" + string(runtime) + "/v1"
	return []string{base + "/invoke", base + "/.well-known/agent-card.json"}
}

// HTTPClient is the minimal standard-library HTTP client boundary used by the
// connector. It exists so tests can use an in-memory fake without TLS or a
// network listener.
type HTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

// Config contains local, per-runtime connector dependencies. Cluster identity
// and endpoint configuration remain in transport.ConnectorConfig. Handler must
// be the internal bridge handler below its network Bearer middleware: the
// external connector token authenticates only to the cluster broker and is
// never forwarded to Handler.
type Config struct {
	Runtime        Runtime
	MaxConcurrency int
	Handler        http.Handler
	TokenSource    TokenSource
	HTTPClient     HTTPClient
}

// Transport constructs reverse HTTPS connectors with one fixed local runtime.
type Transport struct {
	runtime        Runtime
	maxConcurrency int
	handler        http.Handler
	tokenSource    TokenSource
	httpClient     HTTPClient
	backoffMin     time.Duration
	backoffMax     time.Duration
}

var _ basetransport.Transport = (*Transport)(nil)

// NewTransport validates local dependencies. It does not read the token or
// connect to the cluster; Start owns those operations.
func NewTransport(config Config) (*Transport, error) {
	if err := config.Runtime.Validate(); err != nil {
		return nil, err
	}
	if config.MaxConcurrency < 1 || config.MaxConcurrency > maxConnectorConcurrency {
		return nil, errors.New("max concurrency must be between 1 and 8")
	}
	if config.Handler == nil {
		return nil, errors.New("local HTTP handler is required")
	}
	if config.TokenSource == nil {
		return nil, errors.New("connector token source is required")
	}
	client := config.HTTPClient
	if client == nil {
		client = &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &Transport{
		runtime:        config.Runtime,
		maxConcurrency: config.MaxConcurrency,
		handler:        config.Handler,
		tokenSource:    config.TokenSource,
		httpClient:     client,
		backoffMin:     250 * time.Millisecond,
		backoffMax:     30 * time.Second,
	}, nil
}

// Name implements transport.Transport.
func (*Transport) Name() basetransport.TransportName {
	return basetransport.TransportReverseHTTPS
}

// NewConnector implements transport.Transport.
func (factory *Transport) NewConnector(config basetransport.ConnectorConfig) (basetransport.Connector, error) {
	if factory == nil {
		return nil, errors.New("reverse HTTPS transport is unavailable")
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if config.Cluster.Connector.Transport != basetransport.TransportReverseHTTPS {
		return nil, errors.New("cluster profile selects a different transport")
	}
	endpoint, err := config.Cluster.Connector.Endpoint.URL()
	if err != nil {
		return nil, err
	}
	if endpoint.RawPath != "" || endpoint.EscapedPath() != endpoint.Path {
		return nil, errors.New("connector endpoint path must not contain escaped separators")
	}
	return newConnector(factory, config, endpoint), nil
}
