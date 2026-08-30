package managedruntimepolicy_test

import (
	"testing"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/bydctl"
)

// Runtime policy is a managed-only input. Keeping this regression next to the
// new package ensures its addition does not rename or route through the BYD
// command surface.
func TestManagedRuntimePolicyLeavesBYDSurfaceIndependent(t *testing.T) {
	surface := bydctl.ClientLocalSurface()
	if surface.Program != "client-local byd" || surface.LauncherFlag != "launcher" || surface.LauncherLabel != "launcher" || surface.DependencyName != "client-local byd" {
		t.Fatalf("BYD surface changed through managed runtime policy work: %#v", surface)
	}
}
