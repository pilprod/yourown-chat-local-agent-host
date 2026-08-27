// Package managedconnect binds one authenticated registration to one exact
// owner-advertised slot plan and runs its long-lived Substrate Connect stream.
// It is used only by the managed authority surface; BYD never imports it.
package managedconnect

import (
	"context"
	"fmt"

	"github.com/agent-substrate/substrate/pkg/proto/externalproviderpb"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/substrateclient"
)

// SessionAuthorizer mints one short-lived grant together with the exact
// durable registration identity that authorized it.
type SessionAuthorizer interface {
	MintSessionForRegistration(context.Context) (string, managed.SessionGrant, error)
}

type sessionRunner func(
	context.Context,
	externalproviderpb.ExternalProviderBrokerClient,
	string,
	*managed.SessionGrant,
	managed.ConnectAdvertisement,
	substrateclient.SessionBindingFactory,
) error

// Run mints one session, binds the local plan to the server-issued slot policy,
// and transfers grant ownership to RunSessionWithBindingFactory. It performs
// no reconnect: after any terminal stream path, all slot runtimes must drain
// before a new invocation can mint a replacement session.
func Run(
	ctx context.Context,
	rpc externalproviderpb.ExternalProviderBrokerClient,
	authorizer SessionAuthorizer,
	plan managed.Plan,
	factory substrateclient.SessionBindingFactory,
) error {
	return run(ctx, rpc, authorizer, plan, factory, substrateclient.RunSessionWithBindingFactory)
}

func run(
	ctx context.Context,
	rpc externalproviderpb.ExternalProviderBrokerClient,
	authorizer SessionAuthorizer,
	plan managed.Plan,
	factory substrateclient.SessionBindingFactory,
	runSession sessionRunner,
) error {
	if ctx == nil {
		return fmt.Errorf("managed Connect context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if authorizer == nil {
		return fmt.Errorf("managed Connect session authorizer is required")
	}
	if runSession == nil {
		return fmt.Errorf("managed Connect session runner is required")
	}

	registrationUID, grant, err := authorizer.MintSessionForRegistration(ctx)
	if err != nil {
		grant.Destroy()
		return fmt.Errorf("authorize managed Connect session: %w", err)
	}
	policy := grant.SlotPolicy()
	advertisement, err := managed.BindPlanToSlotPolicy(plan, policy)
	if err != nil {
		grant.Destroy()
		return fmt.Errorf("bind managed Connect slots to registration policy: %w", err)
	}
	// The session runner owns grant from this point and must destroy it on every
	// success or failure path.
	return runSession(ctx, rpc, registrationUID, &grant, advertisement, factory)
}
