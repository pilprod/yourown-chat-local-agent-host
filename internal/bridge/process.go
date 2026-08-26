package bridge

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

const maxProcessOutputBytes = 8 << 20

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
	cmd := exec.CommandContext(ctx, binary, args...)
	configureCommandCancellation(cmd)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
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
