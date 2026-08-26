package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	catalog     executionCatalog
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
	requestedOptions, profilePresent, err := parseExecutionOptions(reqCtx)
	if err != nil {
		return e.fail(ctx, reqCtx, queue, "invalid execution profile: "+err.Error())
	}
	externalProfile, externalProfilePresent, err := parseExternalAgentProfile(ctx, reqCtx)
	if err != nil {
		return e.fail(ctx, reqCtx, queue, "invalid external agent profile: "+err.Error())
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

	previousSessionID, pinnedProfile, profileKnown, pinnedExternalProfile, externalProfileKnown := e.sessions.executionContext(sessionKey)
	effectiveOptions, pinProfile, err := resolveExecutionOptions(previousSessionID, pinnedProfile, profileKnown, requestedOptions, profilePresent)
	if err != nil {
		return e.fail(ctx, reqCtx, queue, "invalid execution profile: "+err.Error())
	}
	if err := e.catalog.validate(effectiveOptions); err != nil {
		return e.fail(ctx, reqCtx, queue, "invalid execution profile: "+err.Error())
	}
	instruction, externalPin, pinExternalProfile, err := resolveExternalAgentProfile(previousSessionID, pinnedExternalProfile, externalProfileKnown, externalProfile, externalProfilePresent)
	if err != nil {
		return e.fail(ctx, reqCtx, queue, "invalid external agent profile: "+err.Error())
	}

	digest := requestDigest(prompt, requestedOptions, profilePresent, externalProfile, externalProfilePresent)
	record, previousSessionID, started, err := e.sessions.startInvocation(invocationKey, digest, sessionKey, effectiveOptions)
	if err != nil {
		if strings.Contains(err.Error(), "conflicts") {
			return e.fail(ctx, reqCtx, queue, "A2A message ID conflicts with a different prompt or execution profile in this context")
		}
		return e.fail(ctx, reqCtx, queue, "local agent host state operation failed")
	}
	if !started {
		return e.replay(ctx, reqCtx, queue, invocationKey, sessionKey, record)
	}

	if err := turnCtx.Err(); err != nil {
		if finishErr := e.sessions.finishInvocation(invocationKey, sessionKey, invocationCanceled, "", previousSessionID, "local agent turn canceled", effectiveOptions, false, externalProfilePin{}, false); finishErr != nil {
			return finishErr
		}
		return nil
	}

	response, sessionID, err := e.adapter.Run(turnCtx, previousSessionID, prompt, effectiveOptions, instruction)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			if finishErr := e.sessions.finishInvocation(invocationKey, sessionKey, invocationCanceled, "", sessionID, "local agent turn canceled", effectiveOptions, false, externalProfilePin{}, false); finishErr != nil {
				return finishErr
			}
			// The concurrent A2A cancel request owns the terminal canceled event.
			return nil
		}
		publicMessage := "local agent execution failed"
		if errors.Is(err, context.DeadlineExceeded) {
			publicMessage = "local agent turn timed out"
		}
		if finishErr := e.sessions.finishInvocation(invocationKey, sessionKey, invocationFailed, "", sessionID, publicMessage, effectiveOptions, false, externalProfilePin{}, false); finishErr != nil {
			return e.fail(ctx, reqCtx, queue, "local agent host state operation failed")
		}
		return e.fail(ctx, reqCtx, queue, publicMessage)
	}
	if len(response) > maxResponseBytes {
		const publicMessage = "local agent response exceeds the 256 KiB limit"
		if finishErr := e.sessions.finishInvocation(invocationKey, sessionKey, invocationFailed, "", sessionID, publicMessage, effectiveOptions, false, externalProfilePin{}, false); finishErr != nil {
			return e.fail(ctx, reqCtx, queue, "local agent host state operation failed")
		}
		return e.fail(ctx, reqCtx, queue, publicMessage)
	}
	if err := e.sessions.finishInvocation(invocationKey, sessionKey, invocationCompleted, response, sessionID, "", effectiveOptions, pinProfile, externalPin, pinExternalProfile); err != nil {
		return e.fail(ctx, reqCtx, queue, "local agent host state operation failed")
	}
	return e.complete(ctx, reqCtx, queue, response, effectiveOptions)
}

func resolveExecutionOptions(previousSessionID string, pinned sessionProfile, profileKnown bool, requested executionOptions, profilePresent bool) (executionOptions, bool, error) {
	if previousSessionID != "" && !profileKnown {
		if profilePresent {
			return executionOptions{}, false, fmt.Errorf("this context predates execution profiles; use a new context ID to select a model")
		}
		return executionOptions{}, false, nil
	}
	if profileKnown {
		effective, err := pinned.apply(requested)
		return effective, false, err
	}
	if profilePresent && requested.Model == "" {
		return executionOptions{}, false, fmt.Errorf("model is required when establishing an execution profile")
	}
	return requested, true, nil
}

func (e *agentExecutor) complete(ctx context.Context, reqCtx *a2asrv.RequestContext, queue eventqueue.Queue, response string, options executionOptions) error {
	artifact := a2a.NewArtifactEvent(reqCtx, a2a.TextPart{Text: response})
	artifact.LastChunk = true
	artifact.Artifact.Name = e.name + "-response"
	artifact.Artifact.Extensions = []string{executionProfileExtensionURI}
	artifact.Artifact.Metadata = map[string]any{executionProfileExtensionURI: options.metadata()}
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
		return e.complete(ctx, reqCtx, queue, record.Response, record.Options)
	case invocationFailed:
		return e.fail(ctx, reqCtx, queue, "cached local agent invocation failed")
	case invocationUnknownOutcome:
		return e.fail(ctx, reqCtx, queue, unknownOutcomeMessage)
	case invocationCanceled:
		event := a2a.NewStatusUpdateEvent(reqCtx, a2a.TaskStateCanceled, nil)
		event.Final = true
		return queue.Write(ctx, event)
	case invocationRunning:
		if err := e.sessions.finishInvocation(invocationKey, sessionKey, invocationUnknownOutcome, "", record.SessionID, unknownOutcomeMessage, record.Options, false, externalProfilePin{}, false); err != nil {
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

func requestDigest(prompt string, options executionOptions, profilePresent bool, externalProfile externalAgentProfile, externalProfilePresent bool) string {
	// Preserve the original prompt-only digest for requests that do not use the
	// extension so cached invocations from older host versions remain replayable.
	if !profilePresent && !externalProfilePresent {
		return promptDigest(prompt)
	}
	if !externalProfilePresent {
		payload, err := json.Marshal(struct {
			Version int              `json:"version"`
			Prompt  string           `json:"prompt"`
			Profile executionOptions `json:"profile"`
		}{Version: 1, Prompt: prompt, Profile: options})
		if err != nil {
			panic(err)
		}
		digest := sha256.Sum256(payload)
		return hex.EncodeToString(digest[:])
	}
	payload, err := json.Marshal(struct {
		Version         int                  `json:"version"`
		Prompt          string               `json:"prompt"`
		ProfilePresent  bool                 `json:"profilePresent"`
		Profile         executionOptions     `json:"profile"`
		ExternalProfile externalAgentProfile `json:"externalProfile"`
	}{Version: 2, Prompt: prompt, ProfilePresent: profilePresent, Profile: options, ExternalProfile: externalProfile})
	if err != nil {
		panic(err)
	}
	digest := sha256.Sum256(payload)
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
