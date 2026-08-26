package transport

import (
	"strings"
	"testing"
)

func TestTypedIdentities(t *testing.T) {
	cluster, err := ParseClusterID("gke-prod-1")
	if err != nil {
		t.Fatal(err)
	}
	device, err := ParseDeviceID("019d-device-42")
	if err != nil {
		t.Fatal(err)
	}
	slot, err := ParseSlotID("codex-3")
	if err != nil {
		t.Fatal(err)
	}

	identity := SlotIdentity{Device: DeviceIdentity{ID: device}, ID: slot}
	if err := identity.Validate(); err != nil {
		t.Fatal(err)
	}
	if got, want := identity.Key(), "019d-device-42/codex-3"; got != want {
		t.Fatalf("Key() = %q, want %q", got, want)
	}
	if cluster.String() != "gke-prod-1" {
		t.Fatalf("cluster ID = %q", cluster)
	}
}

func TestIdentifiersRejectUnsafeValues(t *testing.T) {
	invalid := []string{
		"",
		"UPPERCASE",
		"has_underscore",
		"has.dot",
		"has/slash",
		" leading-space",
		"trailing-space ",
		"-leading",
		"trailing-",
		strings.Repeat("a", maxIdentifierLength+1),
	}
	for _, value := range invalid {
		t.Run(value, func(t *testing.T) {
			if _, err := ParseClusterID(value); err == nil {
				t.Fatalf("ParseClusterID(%q) unexpectedly succeeded", value)
			}
			if _, err := ParseDeviceID(value); err == nil {
				t.Fatalf("ParseDeviceID(%q) unexpectedly succeeded", value)
			}
			if _, err := ParseSlotID(value); err == nil {
				t.Fatalf("ParseSlotID(%q) unexpectedly succeeded", value)
			}
		})
	}
}

func TestUnmarshalIdentityDoesNotReplaceValueOnError(t *testing.T) {
	id := DeviceID("device-1")
	if err := id.UnmarshalText([]byte("INVALID")); err == nil {
		t.Fatal("expected invalid identity to be rejected")
	}
	if id != "device-1" {
		t.Fatalf("identity changed after failed decode: %q", id)
	}
}
