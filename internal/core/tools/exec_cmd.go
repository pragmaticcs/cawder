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
	"unicode/utf8"
)

const (
	defaultExecTimeout = 60 * time.Second
	maxExecTimeout     = 10 * time.Minute
)

// limitedBuffer captures a 20% head and 80% circular tail up to maxToolOutputBytes
// so both initial context and trailing compiler/test failure summaries survive.
type limitedBuffer struct {
	mu           sync.Mutex
	head         bytes.Buffer
	tail         []byte
	tailPos      int
	tailFull     bool
	totalWritten int
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	headCap := maxToolOutputBytes / 5
	tailCap := maxToolOutputBytes - headCap

	w.totalWritten += len(p)
	rest := p

	if room := headCap - w.head.Len(); room > 0 {
		take := min(room, len(rest))
		_, _ = w.head.Write(rest[:take])
		rest = rest[take:]
	}
	if len(rest) == 0 || tailCap <= 0 {
		return len(p), nil
	}

	if w.tail == nil {
		w.tail = make([]byte, tailCap)
	}
	if len(rest) >= tailCap {
		copy(w.tail, rest[len(rest)-tailCap:])
		w.tailPos = 0
		w.tailFull = true
		return len(p), nil
	}

	first := min(len(rest), tailCap-w.tailPos)
	copy(w.tail[w.tailPos:], rest[:first])
	if first < len(rest) {
		copy(w.tail[0:], rest[first:])
	}
	w.tailPos = (w.tailPos + len(rest)) % tailCap
	if w.tailPos == 0 || first < len(rest) {
		w.tailFull = true
	}
	return len(p), nil
}

func (w *limitedBuffer) Snapshot() ([]byte, int) {
	w.mu.Lock()
	defer w.mu.Unlock()

	head := w.head.Bytes()
	var tail []byte
	if w.tailFull {
		tail = make([]byte, len(w.tail))
		n := copy(tail, w.tail[w.tailPos:])
		copy(tail[n:], w.tail[:w.tailPos])
	} else if w.tailPos > 0 {
		tail = w.tail[:w.tailPos]
	}

	omitted := w.totalWritten - len(head) - len(tail)
	if omitted <= 0 {
		out := make([]byte, len(head)+len(tail))
		copy(out, head)
		copy(out[len(head):], tail)
		return out, 0
	}

	headTrimmed := trimIncompleteTrailingUTF8(head)
	tailTrimmed := trimIncompleteLeadingUTF8(tail)
	omitted += (len(head) - len(headTrimmed)) + (len(tail) - len(tailTrimmed))

	marker := fmt.Sprintf("\n[... omitted %d bytes ...]\n", omitted)
	out := make([]byte, 0, len(headTrimmed)+len(marker)+len(tailTrimmed))
	out = append(out, headTrimmed...)
	out = append(out, marker...)
	out = append(out, tailTrimmed...)
	return out, omitted
}

func trimIncompleteTrailingUTF8(b []byte) []byte {
	for i := len(b) - 1; i >= max(0, len(b)-utf8.UTFMax); i-- {
		if utf8.RuneStart(b[i]) {
			r, size := utf8.DecodeRune(b[i:])
			if r == utf8.RuneError && size == 1 && i+utf8.UTFMax > len(b) {
				return b[:i]
			}
			break
		}
	}
	return b
}

func trimIncompleteLeadingUTF8(b []byte) []byte {
	for len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	return b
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

	rawOut, _ := out.Snapshot()
	var b strings.Builder
	b.Write(rawOut)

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
