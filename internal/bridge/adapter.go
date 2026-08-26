package bridge

import "context"

type AgentAdapter interface {
	Run(ctx context.Context, previousSessionID, prompt string, options executionOptions) (response string, sessionID string, err error)
}
