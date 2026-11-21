package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

type EditFileTool struct{ sb *Sandbox }

func NewEditFileTool(sb *Sandbox) *EditFileTool { return &EditFileTool{sb: sb} }

func (t *EditFileTool) Name() string { return "edit_file" }

func (t *EditFileTool) Description() string {
	return "Replace one exact occurrence of old text with new text in a file."
}

func (t *EditFileTool) Schema() map[string]any {
	return schemaObject(map[string]any{
		"path": schemaProp("string", "File path relative to the working directory."),
		"old":  schemaProp("string", "Exact text to replace (must match once)."),
		"new":  schemaProp("string", "Replacement text."),
	}, "path", "old", "new")
}

func (t *EditFileTool) Call(ctx context.Context, args json.RawMessage) (ToolCallResult, error) {
	var input struct {
		Path string `json:"path"`
		Old  string `json:"old"`
		New  string `json:"new"`
	}
	if res, ok := decodeArgs(ctx, args, &input); !ok {
		return res, nil
	}
	if input.Path == "" {
		return errResult("path is required")
	}
	if input.Old == "" {
		return errResult("old text is required")
	}
	if input.Old == input.New {
		return errResult("old and new text are identical")
	}

	data, info, err := t.sb.ReadFileStat(input.Path)
	if err != nil {
		return errResult("failed to read %s: %v", input.Path, err)
	}
	src := string(data)

	oldStr, newStr := input.Old, input.New
	count := strings.Count(src, oldStr)
	if count != 1 {
		if stripped := stripLineNumbers(oldStr); stripped != oldStr && strings.Count(src, stripped) == 1 {
			oldStr = stripped
			newStr = stripLineNumbers(newStr)
			count = 1
		}
	}
	if count == 0 {
		return errResult("old text not found in %s", input.Path)
	}
	if count > 1 {
		return errResult("old text matched %d times in %s; include more context so it matches once", count, input.Path)
	}
	if ctx.Err() != nil {
		return errResult("operation cancelled")
	}

	updated := strings.Replace(src, oldStr, newStr, 1)
	if err := t.sb.WriteFileAtomic(input.Path, []byte(updated), info.Mode().Perm()); err != nil {
		return errResult("failed to write %s: %v", input.Path, err)
	}
	return okResult(input.Path, fmt.Sprintf("edited %s", input.Path))
}

func stripLineNumbers(text string) string {
	lines := strings.Split(text, "\n")
	out := make([]string, len(lines))
	sawNonEmpty := false
	for i, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			out[i] = ln
			continue
		}
		sawNonEmpty = true
		stripped, ok := stripLinePrefix(ln)
		if !ok {
			return text
		}
		out[i] = stripped
	}
	if !sawNonEmpty {
		return text
	}
	return strings.Join(out, "\n")
}

func stripLinePrefix(s string) (string, bool) {
	i := 0
	for i < len(s) && s[i] == ' ' {
		i++
	}
	digits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
		digits++
	}
	if digits == 0 || i >= len(s) || s[i] != '\t' {
		return s, false
	}
	return s[i+1:], true
}
