package bridge

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

const maxProcessOutputBytes = 8 << 20

var hostSecretEnvironment = []string{
	"AGENT_HOST_BEARER_TOKEN",
	"AGENT_HOST_BEARER_TOKEN_FILE",
	"BRIDGE_BEARER_TOKEN",
	"BRIDGE_BEARER_TOKEN_FILE",
	"KAGENT_CONFIG_JSON",
	"KAGENT_AGENT_CARD_JSON",
	"YOUROWN_CHAT_MANAGED_SLOT_ID",
	"YOUROWN_CHAT_MANAGED_GENERATION",
	"YOUROWN_CHAT_MANAGED_ACTIVATION",
	"YOUROWN_CHAT_READINESS_TOKEN",
}

type processResult struct {
	Stdout []byte
	Stderr []byte
}

type cappedBuffer struct {
	bytes.Buffer
	limit    int
	exceeded bool
}

func (b *cappedBuffer) Write(data []byte) (int, error) {
	written := len(data)
	remaining := b.limit - b.Len()
	if remaining > 0 {
		if len(data) > remaining {
			data = data[:remaining]
		}
		_, _ = b.Buffer.Write(data)
	}
	if written > remaining {
		b.exceeded = true
	}
	return written, nil
}

func runProcess(ctx context.Context, binary string, args []string, dir, stdin string) (processResult, error) {
	return runProcessWithUnsetEnv(ctx, binary, args, dir, stdin, nil)
}

func runProcessWithUnsetEnv(ctx context.Context, binary string, args []string, dir, stdin string, unsetEnv []string) (processResult, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	configureCommandCancellation(cmd)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	blockedEnvironment := append([]string{}, hostSecretEnvironment...)
	blockedEnvironment = append(blockedEnvironment, unsetEnv...)
	cmd.Env = processEnvironmentWithout(cmd.Environ(), blockedEnvironment)
	stdout := cappedBuffer{limit: maxProcessOutputBytes}
	stderr := cappedBuffer{limit: maxProcessOutputBytes}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return processResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, fmt.Errorf("client process canceled: %w", ctxErr)
		}
		return processResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, fmt.Errorf("client process failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return processResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, fmt.Errorf("client process context failed: %w", err)
	}
	if stdout.exceeded || stderr.exceeded {
		return processResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, fmt.Errorf("client process output exceeded %d bytes", maxProcessOutputBytes)
	}
	return processResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
}

func processEnvironmentWithout(environment, unset []string) []string {
	blocked := make(map[string]struct{}, len(unset))
	for _, name := range unset {
		blocked[name] = struct{}{}
	}
	filtered := make([]string, 0, len(environment))
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		if _, found := blocked[name]; found {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}
