package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	defaultExecTimeout = 60 * time.Second
	maxExecTimeout     = 10 * time.Minute
)

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	truncated bool
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	room := maxToolOutputBytes - w.buf.Len()
	if room <= 0 {
		w.truncated = true
		return len(p), nil
	}
	if len(p) > room {
		_, _ = w.buf.Write(p[:room])
		w.truncated = true
		return len(p), nil
	}
	_, _ = w.buf.Write(p)
	return len(p), nil
}

func (w *limitedBuffer) Snapshot() ([]byte, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	data := make([]byte, w.buf.Len())
	copy(data, w.buf.Bytes())
	return data, w.truncated
}

type ExecCommandTool struct{ sb *Sandbox }

func NewExecCommandTool(sb *Sandbox) *ExecCommandTool { return &ExecCommandTool{sb: sb} }

func (t *ExecCommandTool) Name() string { return "exec_command" }

func (t *ExecCommandTool) Description() string {
	return "Run a shell command and return combined stdout and stderr."
}

func (t *ExecCommandTool) Schema() map[string]any {
	return schemaObject(map[string]any{
		"command":         schemaProp("string", "Shell command to execute."),
		"cwd":             schemaProp("string", "Working directory. Defaults to '.'."),
		"timeout_seconds": schemaProp("integer", "Timeout in seconds (default 60, max 600)."),
	}, "command")
}

func (t *ExecCommandTool) Call(ctx context.Context, args json.RawMessage) (ToolCallResult, error) {
	var input struct {
		Command        string `json:"command"`
		Cwd            string `json:"cwd"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if res, ok := decodeArgs(ctx, args, &input); !ok {
		return res, nil
	}

	command := strings.TrimSpace(input.Command)
	if command == "" {
		return errResult("command is required")
	}

	timeout := defaultExecTimeout
	if input.TimeoutSeconds > 0 {
		timeout = min(time.Duration(input.TimeoutSeconds)*time.Second, maxExecTimeout)
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd, err := t.sb.PrepareCommand(runCtx, command, input.Cwd)
	if err != nil {
		return errResult("%v", err)
	}

	var out limitedBuffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	start := time.Now()
	runErr := cmd.Run()
	elapsed := time.Since(start).Round(time.Millisecond)

	rawOut, wasTruncated := out.Snapshot()
	var b strings.Builder
	b.Write(rawOut)
	if wasTruncated {
		fmt.Fprintf(&b, "\n[output truncated to %d bytes]", maxToolOutputBytes)
	}

	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		fmt.Fprintf(&b, "\n[timed out after %s and was killed]", timeout)
		return ToolCallResult{Content: b.String(), MainArg: command, Error: true}, nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		b.WriteString("\n[cancelled and killed]")
		return ToolCallResult{Content: b.String(), MainArg: command, Error: true}, nil
	}

	var exitErr *exec.ExitError
	switch {
	case runErr == nil:
		fmt.Fprintf(&b, "\n[exit code 0, took %s]", elapsed)
		return okResult(command, b.String())
	case errors.As(runErr, &exitErr):
		fmt.Fprintf(&b, "\n[exit code %d, took %s]", exitErr.ExitCode(), elapsed)
		return ToolCallResult{Content: b.String(), MainArg: command, Error: true}, nil
	default:
		fmt.Fprintf(&b, "\n[failed to run: %s]", runErr)
		return ToolCallResult{Content: b.String(), MainArg: command, Error: true}, nil
	}
}