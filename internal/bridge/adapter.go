package bridge

import "context"

type AgentAdapter interface {
	Run(ctx context.Context, previousSessionID, prompt string) (response string, sessionID string, err error)
}
