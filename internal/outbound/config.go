// Package outbound owns optional process-level configuration and lifecycle for
// reverse HTTPS connectors. It deliberately does not own the local listener.
package outbound

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	basetransport "github.com/pilprod/yourown-chat-local-agent-host/internal/transport"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/transport/reversehttps"
)

const (
	envClusterID       = "AGENT_HOST_CONNECTOR_CLUSTER_ID"
	envControlPlaneURL = "AGENT_HOST_CONNECTOR_CONTROL_PLANE_URL"
	envEndpoint        = "AGENT_HOST_CONNECTOR_ENDPOINT"
	envDeviceID        = "AGENT_HOST_CONNECTOR_DEVICE_ID"
	envSlotID          = "AGENT_HOST_CONNECTOR_SLOT_ID"
	envMaxConcurrency  = "AGENT_HOST_CONNECTOR_MAX_CONCURRENCY"
	envTokenFile       = "AGENT_HOST_CONNECTOR_TOKEN_FILE"
	envRawToken        = "AGENT_HOST_CONNECTOR_TOKEN"

	singleProcessMaxConcurrency = 1
)

var connectorEnvironment = []string{
	envClusterID,
	envControlPlaneURL,
	envEndpoint,
	envDeviceID,
	envSlotID,
	envMaxConcurrency,
	envTokenFile,
}

// Config is the complete non-secret reverse-connector configuration for one
// local process. TokenFile is a path, never token contents.
type Config struct {
	Connector      basetransport.ConnectorConfig
	MaxConcurrency int
	TokenFile      string
}

// LoadConfig loads the optional connector environment. No configured fields
// means local-only mode. Any non-empty connector field enables strict parsing
// and requires the complete minimum configuration.
func LoadConfig(instanceID string) (*Config, error) {
	if _, exists := os.LookupEnv(envRawToken); exists {
		return nil, fmt.Errorf("%s is not supported; use %s", envRawToken, envTokenFile)
	}
	values := make(map[string]string, len(connectorEnvironment))
	configured := false
	for _, name := range connectorEnvironment {
		value := strings.TrimSpace(os.Getenv(name))
		values[name] = value
		configured = configured || value != ""
	}
	if !configured {
		return nil, nil
	}

	for _, name := range []string{envClusterID, envControlPlaneURL, envEndpoint, envDeviceID, envTokenFile} {
		if values[name] == "" {
			return nil, fmt.Errorf("%s is required when outbound connector configuration is enabled", name)
		}
	}

	clusterID, err := basetransport.ParseClusterID(values[envClusterID])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", envClusterID, err)
	}
	controlPlane, err := basetransport.ParseEndpoint(values[envControlPlaneURL])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", envControlPlaneURL, err)
	}
	endpoint, err := basetransport.ParseEndpoint(values[envEndpoint])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", envEndpoint, err)
	}
	deviceID, err := basetransport.ParseDeviceID(values[envDeviceID])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", envDeviceID, err)
	}
	slotValue := values[envSlotID]
	if slotValue == "" {
		slotValue = instanceID
	}
	slotID, err := basetransport.ParseSlotID(slotValue)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", envSlotID, err)
	}

	maxConcurrency := singleProcessMaxConcurrency
	if values[envMaxConcurrency] != "" {
		maxConcurrency, err = strconv.Atoi(values[envMaxConcurrency])
		if err != nil {
			return nil, fmt.Errorf("%s must be an integer", envMaxConcurrency)
		}
	}
	if maxConcurrency != singleProcessMaxConcurrency {
		return nil, fmt.Errorf("%s must be 1; scale capacity with isolated slots", envMaxConcurrency)
	}

	tokenFile, err := filepath.Abs(values[envTokenFile])
	if err != nil {
		return nil, fmt.Errorf("resolve %s", envTokenFile)
	}
	tokenFile = filepath.Clean(tokenFile)
	if _, err := reversehttps.NewFileTokenSource(tokenFile); err != nil {
		return nil, fmt.Errorf("%s must reference an owner-only connector token file: %w", envTokenFile, err)
	}

	config := &Config{
		Connector: basetransport.ConnectorConfig{
			Cluster: basetransport.ClusterProfile{
				ID:           clusterID,
				ControlPlane: controlPlane,
				Connector: basetransport.ConnectorProfile{
					Transport: basetransport.TransportReverseHTTPS,
					Endpoint:  endpoint,
				},
			},
			Identity: basetransport.SlotIdentity{
				Device: basetransport.DeviceIdentity{ID: deviceID},
				ID:     slotID,
			},
		},
		MaxConcurrency: maxConcurrency,
		TokenFile:      tokenFile,
	}
	if err := config.validate(); err != nil {
		return nil, err
	}
	return config, nil
}

func (config Config) validate() error {
	if err := config.Connector.Validate(); err != nil {
		return err
	}
	if config.MaxConcurrency != singleProcessMaxConcurrency {
		return fmt.Errorf("max concurrency must be 1 for one local process")
	}
	if strings.TrimSpace(config.TokenFile) == "" {
		return errors.New("connector token file is required")
	}
	return nil
}
