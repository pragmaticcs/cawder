package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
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
		if stripped := stripLineNumbers(oldStr); stripped != oldStr {
			if sc := strings.Count(src, stripped); sc > 0 {
				oldStr = stripped
				newStr = stripLineNumbers(newStr)
				count = sc
			}
		}
	}
	if count == 0 {
		return errResult("old text not found in %s%s", input.Path, editNotFoundHint(src, oldStr))
	}
	if count > 1 {
		return errResult("old text matched %d times in %s; include more context so it matches once", count, input.Path)
	}
	if ctx.Err() != nil {
		return errResult("operation cancelled")
	}

	idx := strings.Index(src, oldStr)
	startLine := 1 + strings.Count(src[:idx], "\n")
	endLine := startLine + strings.Count(newStr, "\n")
	updated := src[:idx] + newStr + src[idx+len(oldStr):]
	if err := t.sb.WriteFileAtomic(input.Path, []byte(updated), info.Mode().Perm()); err != nil {
		return errResult("failed to write %s: %v", input.Path, err)
	}
	if startLine == endLine {
		return okResult(input.Path, fmt.Sprintf("edited %s (line %d)", input.Path, startLine))
	}
	return okResult(input.Path, fmt.Sprintf("edited %s (lines %d-%d)", input.Path, startLine, endLine))
}

func editNotFoundHint(src, oldStr string) string {
	if strings.Contains(src, "\r\n") && strings.Contains(oldStr, "\n") && !strings.Contains(oldStr, "\r\n") {
		return " (note: file uses CRLF line endings)"
	}
	if hasLeadingByte(src, '\t') && hasLeadingSpaces(oldStr) && !hasLeadingByte(oldStr, '\t') {
		return " (note: file uses tab indentation — preserve exact tabs, or use write_file to rewrite)"
	}
	target := ""
	for _, ln := range strings.Split(oldStr, "\n") {
		if t := strings.TrimSpace(ln); len(t) >= 4 {
			target = t
			break
		}
	}
	if target == "" {
		return ""
	}
	for i, ln := range strings.Split(src, "\n") {
		if strings.Contains(ln, target) {
			return fmt.Sprintf(" (closest line %d: %q)", i+1, truncateUTF8Line(strings.TrimRight(ln, "\r"), 120))
		}
	}
	return ""
}

func hasLeadingByte(s string, prefix byte) bool {
	for _, ln := range strings.Split(s, "\n") {
		if len(ln) > 0 && ln[0] == prefix {
			return true
		}
	}
	return false
}

func hasLeadingSpaces(s string) bool {
	for _, ln := range strings.Split(s, "\n") {
		if strings.HasPrefix(ln, "  ") {
			return true
		}
	}
	return false
}

func truncateUTF8Line(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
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
	if digits == 0 || i >= len(s) {
		return s, false
	}
	if s[i] == '\t' {
		return s[i+1:], true
	}
	if strings.HasPrefix(s[i:], " | ") {
		return s[i+3:], true
	}
	if s[i:] == " |" {
		return "", true
	}
	return s, false
}
