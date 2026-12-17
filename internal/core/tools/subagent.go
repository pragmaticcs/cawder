package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const maxSubagentOutputBytes = 12 * 1024

type SubagentRequest struct {
	Task string `json:"task"`
	Path string `json:"path,omitempty"`
}

type SubagentRunner func(ctx context.Context, req SubagentRequest) (string, error)

type SubagentTool struct {
	sb  *Sandbox
	run SubagentRunner
}

func NewSubagentTool(sb *Sandbox, run SubagentRunner) *SubagentTool {
	return &SubagentTool{sb: sb, run: run}
}

func (t *SubagentTool) Name() string { return "subagent" }

func (t *SubagentTool) Description() string {
	return "Delegate a multi-step read-only codebase search or analysis task to an isolated sub-agent " +
		"and receive a concise factual summary. Use for broad exploration across multiple files without " +
		"bloating context. Do NOT use this to read a single known file or to modify files."
}

func (t *SubagentTool) Schema() map[string]any {
	return schemaObject(map[string]any{
		"task": schemaProp("string", "Specific investigation goal and what facts (paths, symbols, line numbers) to return."),
		"path": schemaProp("string", "Optional starting directory or file path relative to the working directory."),
	}, "task")
}

func (t *SubagentTool) Call(ctx context.Context, args json.RawMessage) (ToolCallResult, error) {
	if t.run == nil {
		return errResult("subagent is not configured")
	}

	var req SubagentRequest
	if res, ok := decodeArgs(ctx, args, &req); !ok {
		return res, nil
	}
	req.Task = strings.TrimSpace(req.Task)
	if req.Task == "" {
		return errResult("task is required")
	}

	req.Path = strings.TrimSpace(req.Path)
	if req.Path != "" && t.sb != nil {
		rel, err := t.sb.Resolve(req.Path)
		if err != nil {
			return errResult("%v", err)
		}
		if _, err := t.sb.Stat(req.Path); err != nil {
			return errResult("failed to access %s: %v", req.Path, err)
		}
		req.Path = filepath.ToSlash(rel)
	}

	out, err := t.run(ctx, req)
	if err != nil {
		return errResult("%v", err)
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return errResult("subagent returned empty response")
	}
	return okResult(truncateSubagentMainArg(req.Task), clampSubagentUTF8(out, maxSubagentOutputBytes))
}

func truncateSubagentMainArg(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= 48 {
		return s
	}
	cut := 45
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func clampSubagentUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const note = "\n[... truncated ...]"
	cut := max(0, maxBytes-len(note))
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + note
}