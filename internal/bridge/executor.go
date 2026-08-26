package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2asrv"
	"github.com/a2aproject/a2a-go/a2asrv/eventqueue"
)

type agentExecutor struct {
	name        string
	adapter     AgentAdapter
	sessions    *sessionStore
	turnTimeout time.Duration
	limiter     chan struct{}
	active      sync.Map
}

const (
	maxPromptBytes   = 1 << 20
	maxResponseBytes = 256 << 10
)

func (e *agentExecutor) Execute(ctx context.Context, reqCtx *a2asrv.RequestContext, queue eventqueue.Queue) error {
	prompt := textFromMessage(reqCtx.Message)
	if prompt == "" {
		return e.fail(ctx, reqCtx, queue, "request must contain a non-empty text part")
	}
	if len(prompt) > maxPromptBytes {
		return e.fail(ctx, reqCtx, queue, "request text exceeds the 1 MiB limit")
	}
	if reqCtx.Message == nil || strings.TrimSpace(reqCtx.Message.ID) == "" {
		return e.fail(ctx, reqCtx, queue, "request must contain an A2A message ID")
	}
	if strings.TrimSpace(reqCtx.ContextID) == "" {
		return e.fail(ctx, reqCtx, queue, "request must contain an A2A context ID")
	}
	select {
	case e.limiter <- struct{}{}:
		defer func() { <-e.limiter }()
	default:
		return e.fail(ctx, reqCtx, queue, "local agent host is busy")
	}

	turnCtx, cancel := context.WithTimeout(ctx, e.turnTimeout)
	e.active.Store(reqCtx.TaskID, cancel)
	defer func() {
		e.active.Delete(reqCtx.TaskID)
		cancel()
	}()

	working := a2a.NewStatusUpdateEvent(reqCtx, a2a.TaskStateWorking, nil)
	if err := queue.Write(ctx, working); err != nil {
		return fmt.Errorf("write working state: %w", err)
	}

	invocationKey := e.name + "/" + reqCtx.ContextID + "/" + reqCtx.Message.ID
	sessionKey := e.name + "/" + reqCtx.ContextID

	digest := promptDigest(prompt)
	record, previousSessionID, started, err := e.sessions.startInvocation(invocationKey, digest, sessionKey)
	if err != nil {
		if strings.Contains(err.Error(), "conflicts with a different prompt") {
			return e.fail(ctx, reqCtx, queue, "A2A message ID conflicts with a different prompt in this context")
		}
		return e.fail(ctx, reqCtx, queue, "local agent host state operation failed")
	}
	if !started {
		return e.replay(ctx, reqCtx, queue, invocationKey, sessionKey, record)
	}

	if err := turnCtx.Err(); err != nil {
		if finishErr := e.sessions.finishInvocation(invocationKey, sessionKey, invocationCanceled, "", previousSessionID, "local agent turn canceled"); finishErr != nil {
			return finishErr
		}
		return nil
	}

	response, sessionID, err := e.adapter.Run(turnCtx, previousSessionID, prompt)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			if finishErr := e.sessions.finishInvocation(invocationKey, sessionKey, invocationCanceled, "", sessionID, "local agent turn canceled"); finishErr != nil {
				return finishErr
			}
			// The concurrent A2A cancel request owns the terminal canceled event.
			return nil
		}
		publicMessage := "local agent execution failed"
		if errors.Is(err, context.DeadlineExceeded) {
			publicMessage = "local agent turn timed out"
		}
		if finishErr := e.sessions.finishInvocation(invocationKey, sessionKey, invocationFailed, "", sessionID, publicMessage); finishErr != nil {
			return e.fail(ctx, reqCtx, queue, "local agent host state operation failed")
		}
		return e.fail(ctx, reqCtx, queue, publicMessage)
	}
	if len(response) > maxResponseBytes {
		const publicMessage = "local agent response exceeds the 256 KiB limit"
		if finishErr := e.sessions.finishInvocation(invocationKey, sessionKey, invocationFailed, "", sessionID, publicMessage); finishErr != nil {
			return e.fail(ctx, reqCtx, queue, "local agent host state operation failed")
		}
		return e.fail(ctx, reqCtx, queue, publicMessage)
	}
	if err := e.sessions.finishInvocation(invocationKey, sessionKey, invocationCompleted, response, sessionID, ""); err != nil {
		return e.fail(ctx, reqCtx, queue, "local agent host state operation failed")
	}
	return e.complete(ctx, reqCtx, queue, response)
}

func (e *agentExecutor) complete(ctx context.Context, reqCtx *a2asrv.RequestContext, queue eventqueue.Queue, response string) error {
	artifact := a2a.NewArtifactEvent(reqCtx, a2a.TextPart{Text: response})
	artifact.LastChunk = true
	artifact.Artifact.Name = e.name + "-response"
	if err := queue.Write(ctx, artifact); err != nil {
		return fmt.Errorf("write response artifact: %w", err)
	}
	completed := a2a.NewStatusUpdateEvent(reqCtx, a2a.TaskStateCompleted, nil)
	completed.Final = true
	if err := queue.Write(ctx, completed); err != nil {
		return fmt.Errorf("write completed state: %w", err)
	}
	return nil
}

func (e *agentExecutor) Cancel(ctx context.Context, reqCtx *a2asrv.RequestContext, queue eventqueue.Queue) error {
	if cancel, ok := e.active.Load(reqCtx.TaskID); ok {
		cancel.(context.CancelFunc)()
	}
	event := a2a.NewStatusUpdateEvent(reqCtx, a2a.TaskStateCanceled, nil)
	event.Final = true
	return queue.Write(ctx, event)
}

func (e *agentExecutor) replay(ctx context.Context, reqCtx *a2asrv.RequestContext, queue eventqueue.Queue, invocationKey, sessionKey string, record invocationRecord) error {
	switch record.Status {
	case invocationCompleted:
		return e.complete(ctx, reqCtx, queue, record.Response)
	case invocationFailed:
		return e.fail(ctx, reqCtx, queue, "cached local agent invocation failed")
	case invocationUnknownOutcome:
		return e.fail(ctx, reqCtx, queue, unknownOutcomeMessage)
	case invocationCanceled:
		event := a2a.NewStatusUpdateEvent(reqCtx, a2a.TaskStateCanceled, nil)
		event.Final = true
		return queue.Write(ctx, event)
	case invocationRunning:
		if err := e.sessions.finishInvocation(invocationKey, sessionKey, invocationUnknownOutcome, "", record.SessionID, unknownOutcomeMessage); err != nil {
			return e.fail(ctx, reqCtx, queue, "local agent host state operation failed")
		}
		return e.fail(ctx, reqCtx, queue, unknownOutcomeMessage)
	default:
		return e.fail(ctx, reqCtx, queue, "cached invocation has an unsupported state")
	}
}

func promptDigest(prompt string) string {
	digest := sha256.Sum256([]byte(prompt))
	return hex.EncodeToString(digest[:])
}

func (e *agentExecutor) fail(ctx context.Context, reqCtx *a2asrv.RequestContext, queue eventqueue.Queue, publicMessage string) error {
	message := a2a.NewMessageForTask(a2a.MessageRoleAgent, reqCtx, a2a.TextPart{Text: publicMessage})
	event := a2a.NewStatusUpdateEvent(reqCtx, a2a.TaskStateFailed, message)
	event.Final = true
	if err := queue.Write(ctx, event); err != nil {
		return fmt.Errorf("write failed state: %w", err)
	}
	return nil
}

func textFromMessage(message *a2a.Message) string {
	if message == nil {
		return ""
	}
	var parts []string
	for _, part := range message.Parts {
		if text, ok := part.(a2a.TextPart); ok && strings.TrimSpace(text.Text) != "" {
			parts = append(parts, text.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}
