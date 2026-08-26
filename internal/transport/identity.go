package transport

import (
	"fmt"
	"regexp"
)

const maxIdentifierLength = 63

var identifierPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// ClusterID is the stable, non-secret identifier of a cluster profile.
type ClusterID string

// DeviceID is the stable, non-secret identifier of one enrolled client
// device. It does not authenticate the device.
type DeviceID string

// SlotID identifies one isolated runtime slot on a device. A slot owns its
// runner state, workspace, and local provider-auth home outside this package.
type SlotID string

// ParseClusterID validates and returns a ClusterID.
func ParseClusterID(value string) (ClusterID, error) {
	if err := validateIdentifier("cluster ID", value); err != nil {
		return "", err
	}
	return ClusterID(value), nil
}

// String returns the cluster identifier.
func (id ClusterID) String() string { return string(id) }

// Validate checks that id is a lowercase DNS-label-compatible identifier.
func (id ClusterID) Validate() error { return validateIdentifier("cluster ID", string(id)) }

// MarshalText validates id before serializing it.
func (id ClusterID) MarshalText() ([]byte, error) {
	if err := id.Validate(); err != nil {
		return nil, err
	}
	return []byte(id), nil
}

// UnmarshalText validates text before replacing id.
func (id *ClusterID) UnmarshalText(text []byte) error {
	parsed, err := ParseClusterID(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// ParseDeviceID validates and returns a DeviceID.
func ParseDeviceID(value string) (DeviceID, error) {
	if err := validateIdentifier("device ID", value); err != nil {
		return "", err
	}
	return DeviceID(value), nil
}

// String returns the device identifier.
func (id DeviceID) String() string { return string(id) }

// Validate checks that id is a lowercase DNS-label-compatible identifier.
func (id DeviceID) Validate() error { return validateIdentifier("device ID", string(id)) }

// MarshalText validates id before serializing it.
func (id DeviceID) MarshalText() ([]byte, error) {
	if err := id.Validate(); err != nil {
		return nil, err
	}
	return []byte(id), nil
}

// UnmarshalText validates text before replacing id.
func (id *DeviceID) UnmarshalText(text []byte) error {
	parsed, err := ParseDeviceID(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// ParseSlotID validates and returns a SlotID.
func ParseSlotID(value string) (SlotID, error) {
	if err := validateIdentifier("slot ID", value); err != nil {
		return "", err
	}
	return SlotID(value), nil
}

// String returns the slot identifier.
func (id SlotID) String() string { return string(id) }

// Validate checks that id is a lowercase DNS-label-compatible identifier.
func (id SlotID) Validate() error { return validateIdentifier("slot ID", string(id)) }

// MarshalText validates id before serializing it.
func (id SlotID) MarshalText() ([]byte, error) {
	if err := id.Validate(); err != nil {
		return nil, err
	}
	return []byte(id), nil
}

// UnmarshalText validates text before replacing id.
func (id *SlotID) UnmarshalText(text []byte) error {
	parsed, err := ParseSlotID(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// DeviceIdentity names an enrolled device without carrying authentication
// material. Authentication proofs belong to a separate boundary.
type DeviceIdentity struct {
	ID DeviceID
}

// Validate checks the device identity.
func (identity DeviceIdentity) Validate() error {
	return identity.ID.Validate()
}

// SlotIdentity names one isolated runtime slot on an enrolled device.
type SlotIdentity struct {
	Device DeviceIdentity
	ID     SlotID
}

// Validate checks both parts of the slot identity.
func (identity SlotIdentity) Validate() error {
	if err := identity.Device.Validate(); err != nil {
		return fmt.Errorf("device: %w", err)
	}
	if err := identity.ID.Validate(); err != nil {
		return fmt.Errorf("slot: %w", err)
	}
	return nil
}

// Key returns a stable, human-readable composite identity. It is an identifier,
// not an authentication credential.
func (identity SlotIdentity) Key() string {
	return identity.Device.ID.String() + "/" + identity.ID.String()
}

func validateIdentifier(kind, value string) error {
	if len(value) == 0 || len(value) > maxIdentifierLength || !identifierPattern.MatchString(value) {
		return fmt.Errorf("%s must be 1-%d lowercase letters, digits, or hyphens and start and end with a letter or digit", kind, maxIdentifierLength)
	}
	return nil
}
