//go:build !darwin && !linux

package managedproviderlogin

import (
	"fmt"

	"github.com/pilprod/yourown-chat-local-agent-host/internal/managedruntimecontract"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/materialize"
)

type pinnedProviderHome struct{}

func pinProviderHomeForLogin(string) (*pinnedProviderHome, error) {
	return nil, fmt.Errorf("managed provider login provider-home pinning requires Linux or macOS")
}

func (*pinnedProviderHome) Close() error { return nil }

func (*pinnedProviderHome) Reseal(materialize.Provider, managedruntimecontract.Contract) error {
	return fmt.Errorf("managed provider login provider-home pinning requires Linux or macOS")
}
