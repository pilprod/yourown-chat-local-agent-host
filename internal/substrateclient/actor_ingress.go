package substrateclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
)

var ErrActorIngressProxy = errors.New("managed Actor ingress proxy failed")

// ActorRuntimeDialer opens one non-reconnecting byte stream to the currently
// active runtime in slotID. It must fail when the slot is empty, starting,
// terminating, or bound to a different Actor incarnation.
type ActorRuntimeDialer interface {
	DialActorRuntime(context.Context, string) (net.Conn, error)
}

// NewActorIngressAcceptor binds one advertised slot to its local runtime. The
// cluster never supplies an endpoint: that trust decision remains entirely in
// the owner-configured runtime controller implementing ActorRuntimeDialer.
func NewActorIngressAcceptor(slotID string, dialer ActorRuntimeDialer) (ActorIngressAcceptor, error) {
	if !validExternalIdentity(slotID) {
		return nil, fmt.Errorf("managed Actor ingress slot ID is invalid")
	}
	if dialer == nil {
		return nil, fmt.Errorf("managed Actor runtime dialer is required")
	}
	return func(ctx context.Context, ingress net.Conn) error {
		if ctx == nil || ingress == nil {
			return ErrActorIngressProxy
		}
		runtime, err := dialer.DialActorRuntime(ctx, slotID)
		if err != nil || runtime == nil {
			return ErrActorIngressProxy
		}
		defer runtime.Close()
		return proxyActorIngress(ctx, ingress, runtime)
	}, nil
}

type actorIngressCloseWriter interface {
	CloseWrite() error
}

type actorIngressCopyResult struct {
	err error
}

func proxyActorIngress(ctx context.Context, ingress, runtime net.Conn) error {
	if ctx == nil || ingress == nil || runtime == nil {
		return ErrActorIngressProxy
	}
	ingressWriter, ingressOK := ingress.(actorIngressCloseWriter)
	runtimeWriter, runtimeOK := runtime.(actorIngressCloseWriter)
	if !ingressOK || !runtimeOK {
		return ErrActorIngressProxy
	}

	copyCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan actorIngressCopyResult, 2)
	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			_ = ingress.Close()
			_ = runtime.Close()
		})
	}
	go func() {
		<-copyCtx.Done()
		closeBoth()
	}()
	go copyActorIngress(runtime, ingress, runtimeWriter, results)
	go copyActorIngress(ingress, runtime, ingressWriter, results)

	first := <-results
	if first.err != nil {
		cancel()
	}
	second := <-results
	if err := ctx.Err(); err != nil {
		return err
	}
	if first.err != nil || second.err != nil {
		return ErrActorIngressProxy
	}
	return nil
}

func copyActorIngress(destination io.Writer, source io.Reader, destinationWriter actorIngressCloseWriter, results chan<- actorIngressCopyResult) {
	_, err := io.Copy(destination, source)
	if err == nil {
		err = destinationWriter.CloseWrite()
	}
	results <- actorIngressCopyResult{err: err}
}
