package transport

import (
	"context"
	"testing"
	"time"
)

func TestConnectorConfigValidation(t *testing.T) {
	device, err := ParseDeviceID("device-1")
	if err != nil {
		t.Fatal(err)
	}
	slot, err := ParseSlotID("slot-1")
	if err != nil {
		t.Fatal(err)
	}
	config := ConnectorConfig{
		Cluster:  validClusterProfile(t),
		Identity: SlotIdentity{Device: DeviceIdentity{ID: device}, ID: slot},
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	config.Identity.ID = ""
	if err := config.Validate(); err == nil {
		t.Fatal("expected empty slot identity to be rejected")
	}
}

func TestConnectorStateTransitions(t *testing.T) {
	valid := [][2]ConnectorState{
		{StateStopped, StateStarting},
		{StateStarting, StateReady},
		{StateReady, StateReconnecting},
		{StateReconnecting, StateReady},
		{StateReady, StateStopping},
		{StateStopping, StateStopped},
		{StateFailed, StateStarting},
		{StateReady, StateReady},
	}
	for _, transition := range valid {
		if !transition[0].CanTransitionTo(transition[1]) {
			t.Errorf("expected %s -> %s to be valid", transition[0], transition[1])
		}
	}

	invalid := [][2]ConnectorState{
		{StateStopped, StateReady},
		{StateStarting, StateStopped},
		{StateStopping, StateReady},
		{StateFailed, StateReady},
		{"unknown", StateStarting},
		{StateReady, "unknown"},
	}
	for _, transition := range invalid {
		if transition[0].CanTransitionTo(transition[1]) {
			t.Errorf("expected %s -> %s to be invalid", transition[0], transition[1])
		}
	}
}

func TestConnectorStatusValidation(t *testing.T) {
	status := ConnectorStatus{State: StateReady, ChangedAt: time.Now()}
	if err := status.Validate(); err != nil {
		t.Fatalf("valid status rejected: %v", err)
	}
	if err := (ConnectorStatus{State: StateReady}).Validate(); err == nil {
		t.Fatal("expected missing change time to be rejected")
	}
	if err := (ConnectorStatus{State: "unknown", ChangedAt: time.Now()}).Validate(); err == nil {
		t.Fatal("expected unknown state to be rejected")
	}
}

func TestTransportAndConnectorContracts(t *testing.T) {
	var _ Transport = fakeTransport{}
	var _ Connector = (*fakeConnector)(nil)

	connector, err := (fakeTransport{}).NewConnector(ConnectorConfig{})
	if err == nil || connector != nil {
		t.Fatal("transport must reject invalid connector config")
	}
}

type fakeTransport struct{}

func (fakeTransport) Name() TransportName { return TransportReverseHTTPS }

func (fakeTransport) NewConnector(config ConnectorConfig) (Connector, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	return &fakeConnector{}, nil
}

type fakeConnector struct{}

func (*fakeConnector) Start(context.Context) error { return nil }
func (*fakeConnector) Stop(context.Context) error  { return nil }
func (*fakeConnector) Status() ConnectorStatus {
	return ConnectorStatus{State: StateStopped, ChangedAt: time.Now()}
}
