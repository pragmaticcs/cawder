package tools

import (
	"context"
	"encoding/json"
	"fmt"
)

const maxToolOutputBytes = 100 * 1024

type Tool interface {
	Name() string
	Description() string
	Schema() map[string]any
	Call(ctx context.Context, args json.RawMessage) (ToolCallResult, error)
}

type ToolCallResult struct {
	Content string
	MainArg string
	Error   bool
}

func schemaProp(typ, desc string) map[string]any {
	return map[string]any{
		"type":        typ,
		"description": desc,
	}
}

func schemaObject(props map[string]any, required ...string) map[string]any {
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func okResult(mainArg, content string) (ToolCallResult, error) {
	return ToolCallResult{Content: content, MainArg: mainArg}, nil
}

func errResult(format string, a ...any) (ToolCallResult, error) {
	return ToolCallResult{
		Content: "error: " + fmt.Sprintf(format, a...),
		Error:   true,
	}, nil
}

func decodeArgs(ctx context.Context, args json.RawMessage, dst any) (ToolCallResult, bool) {
	if ctx.Err() != nil {
		r, _ := errResult("operation cancelled")
		return r, false
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, dst); err != nil {
			r, _ := errResult("invalid arguments: %v", err)
			return r, false
		}
	}
	return ToolCallResult{}, true
}