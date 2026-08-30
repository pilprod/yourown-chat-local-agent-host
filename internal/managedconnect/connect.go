// Package managedconnect binds one authenticated registration to one exact
// owner-advertised slot plan and runs its long-lived Substrate Connect stream.
// It is used only by the managed authority surface; BYD never imports it.
package managedconnect

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"sync/atomic"
	"time"

	"github.com/agent-substrate/substrate/pkg/proto/externalproviderpb"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/managed"
	"github.com/pilprod/yourown-chat-local-agent-host/internal/substrateclient"
)

const (
	initialReconnectDelay = time.Second
	maximumReconnectDelay = 30 * time.Second
)

// ErrReadySessionRecoveryUnsupported reports that a previously Ready
// generation was drained after transport loss. The current cluster contract
// cannot yet replay the exact existing Herder.Run onto a replacement
// generation, so publishing a replacement Worker would risk false readiness.
var ErrReadySessionRecoveryUnsupported = errors.New("managed Connect cannot recover a Ready generation without exact cluster Run replay")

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

// Run keeps one managed provider registration connected until ctx is canceled
// or a fail-closed error occurs. Every attempt mints a fresh short-lived grant,
// binds the local plan to the repeated server-issued slot policy, and transfers
// grant ownership to RunSessionWithBindingFactory. A transient stream or mint
// failure is retried only before the client observes Ready. Once a generation
// crosses Ready, every terminal path drains its local runtimes and fails closed:
// current Substrate cannot replay the exact existing Herder.Run onto a new
// generation. A Broker ABORTED replacement is also terminal so two clients
// sharing a registration cannot continuously steal the generation.
func Run(
	ctx context.Context,
	rpc externalproviderpb.ExternalProviderBrokerClient,
	authorizer SessionAuthorizer,
	plan managed.Plan,
	factory substrateclient.SessionBindingFactory,
) error {
	return supervise(ctx, rpc, authorizer, plan, factory, supervisorDependencies{
		runSession: substrateclient.RunSessionWithBindingFactory,
		wait:       waitForReconnect,
		jitter:     jitterReconnectDelay,
	})
}

type supervisorDependencies struct {
	runSession sessionRunner
	wait       func(context.Context, time.Duration) error
	jitter     func(time.Duration) time.Duration
}

func supervise(
	ctx context.Context,
	rpc externalproviderpb.ExternalProviderBrokerClient,
	authorizer SessionAuthorizer,
	plan managed.Plan,
	factory substrateclient.SessionBindingFactory,
	deps supervisorDependencies,
) error {
	if ctx == nil {
		return fmt.Errorf("managed Connect context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if deps.runSession == nil || deps.wait == nil || deps.jitter == nil {
		return fmt.Errorf("managed Connect supervisor is not configured")
	}

	delay := initialReconnectDelay
	for {
		var reachedReady atomic.Bool
		observedFactory := factory
		if factory != nil {
			observedFactory = func(factoryContext context.Context, generation uint64, egress substrateclient.ActorEgressDialer) (substrateclient.SessionBinding, error) {
				reachedReady.Store(true)
				return factory(factoryContext, generation, egress)
			}
		}
		err := run(ctx, rpc, authorizer, plan, observedFactory, deps.runSession)
		if !isReconnectable(err) {
			return err
		}
		if contextErr := ctx.Err(); contextErr != nil {
			return contextErr
		}
		if reachedReady.Load() {
			// The binding has drained before run returned, but the cluster still
			// regards an existing Actor as RUNNING and does not replay its exact
			// Run onto this process. Reconnecting would publish a Worker that may
			// have no corresponding local runtime.
			return fmt.Errorf("%w: %w", ErrReadySessionRecoveryUnsupported, err)
		}
		wait := deps.jitter(delay)
		if wait <= 0 || wait > delay {
			return fmt.Errorf("managed Connect reconnect scheduler returned an invalid delay")
		}
		if err := deps.wait(ctx, wait); err != nil {
			return err
		}
		delay = nextReconnectDelay(delay)
	}
}

func isReconnectable(err error) bool {
	if err == nil {
		return false
	}
	if errorsIsAny(err,
		substrateclient.ErrSessionProtocol,
		substrateclient.ErrSessionBinding,
		substrateclient.ErrSessionCleanup,
		substrateclient.ErrSessionReplaced,
	) {
		return false
	}
	return errorsIsAny(err,
		substrateclient.ErrBrokerTransient,
		substrateclient.ErrSessionTransient,
		context.Canceled,
		context.DeadlineExceeded,
	)
}

func errorsIsAny(err error, targets ...error) bool {
	for _, target := range targets {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func waitForReconnect(ctx context.Context, delay time.Duration) error {
	if ctx == nil {
		return fmt.Errorf("managed Connect context is required")
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// jitterReconnectDelay uses equal jitter: every wait is in [delay/2, delay].
// Randomness is not an authority or credential; crypto/rand avoids shared
// mutable PRNG state, and entropy failure safely falls back to the upper bound.
func jitterReconnectDelay(delay time.Duration) time.Duration {
	minimum := delay / 2
	span := delay - minimum
	if span <= 0 {
		return delay
	}
	offset, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(span)+1))
	if err != nil {
		return delay
	}
	return minimum + time.Duration(offset.Int64())
}

func nextReconnectDelay(current time.Duration) time.Duration {
	if current >= maximumReconnectDelay/2 {
		return maximumReconnectDelay
	}
	return current * 2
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
