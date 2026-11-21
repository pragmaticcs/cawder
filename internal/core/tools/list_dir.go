package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

const maxListDirEntries = 500

type ListDirTool struct{ sb *Sandbox }

func NewListDirTool(sb *Sandbox) *ListDirTool { return &ListDirTool{sb: sb} }

func (t *ListDirTool) Name() string { return "list_dir" }

func (t *ListDirTool) Description() string {
	return "List directory entries sorted by name. Directories end with '/'."
}

func (t *ListDirTool) Schema() map[string]any {
	return schemaObject(map[string]any{
		"path": schemaProp("string", "Directory path relative to the working directory. Defaults to '.'."),
	})
}

func (t *ListDirTool) Call(ctx context.Context, args json.RawMessage) (ToolCallResult, error) {
	var input struct {
		Path string `json:"path"`
	}
	if res, ok := decodeArgs(ctx, args, &input); !ok {
		return res, nil
	}

	path := input.Path
	if path == "" {
		path = "."
	}

	entries, err := t.sb.ReadDir(path)
	if err != nil {
		return errResult("failed to list %s: %v", path, err)
	}
	if ctx.Err() != nil {
		return errResult("operation cancelled")
	}
	if len(entries) == 0 {
		return okResult(path, fmt.Sprintf("[%s: empty directory]", path))
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		names = append(names, name)
	}
	sort.Strings(names)

	if len(names) > maxListDirEntries {
		omitted := len(names) - maxListDirEntries
		names = append(names[:maxListDirEntries], fmt.Sprintf("[... %d more entries]", omitted))
	}
	return okResult(path, strings.Join(names, "\n"))
}
