package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

const maxCommandOutputBytes = 64 << 10

// ErrCommandFailed reports an unsuccessful command without including command
// arguments or process output, either of which may contain sensitive paths.
var ErrCommandFailed = errors.New("runner command failed")

// Command describes a shell-free process invocation. A nil Environment inherits
// the current environment; a non-nil Environment is used exactly as provided.
type Command struct {
	Path        string
	Arguments   []string
	Directory   string
	Environment []string
	// Stdin, Stdout, and Stderr are optional direct child streams used only by
	// Start. Run remains a bounded, machine-readable probe surface and ignores
	// these fields. Callers that set the streams must not also treat process
	// output as structured lifecycle data.
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// CommandResult contains only stdout required for machine-readable lifecycle
// probes. Stderr is deliberately never captured or returned.
type CommandResult struct {
	Stdout string
}

// Process is a directly managed child process. Err is meaningful after Done is
// closed. Terminate and Kill affect the complete process group where supported.
type Process interface {
	Done() <-chan struct{}
	Err() error
	Terminate() error
	Kill() error
}

// ProcessGroupWaiter is the stronger optional capability required before a
// caller mutates state that surviving descendants could still reach. A
// successful Kill signal alone does not prove the group has disappeared.
type ProcessGroupWaiter interface {
	WaitForProcessGroupExit(time.Duration) error
}

// Executor is dependency-injected so runner tests and callers do not need a
// Docker daemon or authenticated provider clients.
type Executor interface {
	LookPath(string) (string, error)
	Run(context.Context, Command) (CommandResult, error)
	Start(context.Context, Command) (Process, error)
}

// OSExecutor executes commands using the Go standard library.
type OSExecutor struct{}

// NewOSExecutor returns the production command executor.
func NewOSExecutor() *OSExecutor {
	return &OSExecutor{}
}

func (e *OSExecutor) LookPath(file string) (string, error) {
	path, err := exec.LookPath(file)
	if err != nil {
		return "", fmt.Errorf("resolve runner executable: %w", err)
	}
	return path, nil
}

func (e *OSExecutor) Run(ctx context.Context, command Command) (CommandResult, error) {
	if err := ctx.Err(); err != nil {
		return CommandResult{}, err
	}
	cmd := exec.CommandContext(ctx, command.Path, command.Arguments...)
	cmd.Dir = command.Directory
	cmd.Env = cloneStrings(command.Environment)
	configureProcessGroup(cmd)
	cmd.Cancel = func() error {
		err := killProcessGroup(cmd)
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}
	stdout := cappedBuffer{limit: maxCommandOutputBytes}
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CommandResult{}, ctxErr
		}
		return CommandResult{}, fmt.Errorf("%w: %v", ErrCommandFailed, err)
	}
	if stdout.exceeded {
		return CommandResult{}, fmt.Errorf("%w: stdout exceeded %d bytes", ErrCommandFailed, maxCommandOutputBytes)
	}
	return CommandResult{Stdout: stdout.String()}, nil
}

func (e *OSExecutor) Start(ctx context.Context, command Command) (Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(command.Path, command.Arguments...)
	cmd.Dir = command.Directory
	cmd.Env = cloneStrings(command.Environment)
	cmd.Stdin = command.Stdin
	cmd.Stdout = command.Stdout
	cmd.Stderr = command.Stderr
	configureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCommandFailed, err)
	}
	process := &osProcess{cmd: cmd, done: make(chan struct{})}
	go process.wait()
	return process, nil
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

type osProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	mu   sync.RWMutex
	err  error
}

func (p *osProcess) wait() {
	err := p.cmd.Wait()
	p.mu.Lock()
	p.err = err
	p.mu.Unlock()
	close(p.done)
}

func (p *osProcess) Done() <-chan struct{} {
	return p.done
}

func (p *osProcess) Err() error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.err
}

func (p *osProcess) Terminate() error {
	return terminateProcessGroup(p.cmd)
}

func (p *osProcess) Kill() error {
	return killProcessGroup(p.cmd)
}

func cloneStrings(values []string) []string {
	if values == nil {
		return nil
	}
	return append([]string(nil), values...)
}
