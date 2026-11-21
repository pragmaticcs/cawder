package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

type WriteFileTool struct{ sb *Sandbox }

func NewWriteFileTool(sb *Sandbox) *WriteFileTool { return &WriteFileTool{sb: sb} }

func (t *WriteFileTool) Name() string { return "write_file" }

func (t *WriteFileTool) Description() string {
	return "Write full content to a file, creating parent directories and overwriting if it exists."
}

func (t *WriteFileTool) Schema() map[string]any {
	return schemaObject(map[string]any{
		"path":    schemaProp("string", "File path relative to the working directory."),
		"content": schemaProp("string", "Full file content."),
	}, "path", "content")
}

func (t *WriteFileTool) Call(ctx context.Context, args json.RawMessage) (ToolCallResult, error) {
	var input struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if res, ok := decodeArgs(ctx, args, &input); !ok {
		return res, nil
	}
	if input.Path == "" {
		return errResult("path is required")
	}

	mode := os.FileMode(0o644)
	if info, err := t.sb.Stat(input.Path); err == nil {
		if info.IsDir() {
			return errResult("%s is a directory", input.Path)
		}
		mode = info.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return errResult("failed to stat %s: %v", input.Path, err)
	}

	if ctx.Err() != nil {
		return errResult("operation cancelled")
	}
	if err := t.sb.WriteFileAtomic(input.Path, []byte(input.Content), mode); err != nil {
		return errResult("failed to write %s: %v", input.Path, err)
	}
	return okResult(input.Path, fmt.Sprintf("wrote %d bytes to %s", len(input.Content), input.Path))
}