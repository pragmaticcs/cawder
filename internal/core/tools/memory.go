package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

type MemoryStore interface {
	Save(scope, key, content string) (string, error)
	Forget(scope, key string) (bool, error)
	List(scope string) (string, error)
	SearchSessions(query string, maxResults int) (string, error)
}

type MemoryTool struct {
	store MemoryStore
}

func NewMemoryTool(store MemoryStore) *MemoryTool {
	return &MemoryTool{store: store}
}

func (t *MemoryTool) Name() string { return "memory" }

func (t *MemoryTool) Description() string {
	return "Manage persistent memory across sessions or search past session transcripts. " +
		"Use action='save' ONLY for durable facts useful in future sessions (build/test commands, repo conventions, recurring gotchas, user preferences) — " +
		"never for current task state, temporary bugs, or details obvious from reading files. " +
		"Use 'forget' to delete stale entries, 'list' to view stored memories, or 'search_sessions' to recall past conversations."
}

func (t *MemoryTool) Schema() map[string]any {
	return schemaObject(map[string]any{
		"action": map[string]any{
			"type":        "string",
			"enum":        []string{"save", "forget", "list", "search_sessions"},
			"description": "Operation to perform.",
		},
		"scope": map[string]any{
			"type":        "string",
			"enum":        []string{"project", "global"},
			"description": "Memory scope for save/forget/list. Save and forget default to 'project'; list defaults to both.",
		},
		"key":     schemaProp("string", "Short topic slug (e.g. 'build', 'style', 'gotchas') for save or forget."),
		"content": schemaProp("string", "Concise durable fact(s) to store under key (replaces any previous value for that key)."),
		"query":   schemaProp("string", "Search keywords for search_sessions."),
	}, "action")
}

func (t *MemoryTool) Call(ctx context.Context, args json.RawMessage) (ToolCallResult, error) {
	if t.store == nil {
		return errResult("persistent memory is not enabled")
	}

	var input struct {
		Action  string `json:"action"`
		Scope   string `json:"scope"`
		Key     string `json:"key"`
		Content string `json:"content"`
		Query   string `json:"query"`
	}
	if res, ok := decodeArgs(ctx, args, &input); !ok {
		return res, nil
	}

	action := strings.ToLower(strings.TrimSpace(input.Action))
	switch action {
	case "save":
		if strings.TrimSpace(input.Key) == "" {
			return errResult("key is required for save")
		}
		if strings.TrimSpace(input.Content) == "" {
			return errResult("content is required for save")
		}
		msg, err := t.store.Save(input.Scope, input.Key, input.Content)
		if err != nil {
			return errResult("%v", err)
		}
		return okResult("save "+input.Key, msg)

	case "forget":
		if strings.TrimSpace(input.Key) == "" {
			return errResult("key is required for forget")
		}
		removed, err := t.store.Forget(input.Scope, input.Key)
		if err != nil {
			return errResult("%v", err)
		}
		if !removed {
			return okResult("forget "+input.Key, fmt.Sprintf("no memory found for key %q", input.Key))
		}
		return okResult("forget "+input.Key, fmt.Sprintf("forgot memory %q", input.Key))

	case "list":
		out, err := t.store.List(input.Scope)
		if err != nil {
			return errResult("%v", err)
		}
		return okResult("list", out)

	case "search_sessions":
		if strings.TrimSpace(input.Query) == "" {
			return errResult("query is required for search_sessions")
		}
		out, err := t.store.SearchSessions(input.Query, 5)
		if err != nil {
			return errResult("%v", err)
		}
		return okResult(input.Query, out)

	default:
		return errResult("unknown action %q (want save, forget, list, or search_sessions)", input.Action)
	}
}
