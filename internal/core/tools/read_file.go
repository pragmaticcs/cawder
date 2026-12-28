package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	defaultReadFileLines = 250
	maxReadFileLineBytes = 10 * 1024 * 1024
)

type ReadFileTool struct{ sb *Sandbox }

func NewReadFileTool(sb *Sandbox) *ReadFileTool { return &ReadFileTool{sb: sb} }

func (t *ReadFileTool) Name() string { return "read_file" }

func (t *ReadFileTool) Description() string {
	return "Read lines from a file with 1-based line numbers."
}

func (t *ReadFileTool) Schema() map[string]any {
	return schemaObject(map[string]any{
		"path":   schemaProp("string", "File path relative to the working directory."),
		"offset": schemaProp("integer", "1-based start line. Defaults to 1."),
		"limit":  schemaProp("integer", fmt.Sprintf("Max lines to return. Defaults to %d.", defaultReadFileLines)),
	}, "path")
}

func (t *ReadFileTool) Call(ctx context.Context, args json.RawMessage) (ToolCallResult, error) {
	var input struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  *int   `json:"limit"`
	}
	if res, ok := decodeArgs(ctx, args, &input); !ok {
		return res, nil
	}
	if input.Path == "" {
		return errResult("path is required")
	}

	offset := max(1, input.Offset)
	limit := defaultReadFileLines
	if input.Limit != nil {
		if *input.Limit <= 0 {
			return errResult("limit must be greater than 0")
		}
		limit = *input.Limit
	}

	f, err := t.sb.Open(input.Path)
	if err != nil {
		return errResult("failed to open %s: %v", input.Path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), maxReadFileLineBytes)

	var b strings.Builder
	lineNo, linesReturned := 0, 0
	more := false

	for scanner.Scan() {
		if ctx.Err() != nil {
			return errResult("operation cancelled")
		}
		raw := scanner.Bytes()
		if bytes.IndexByte(raw, 0) >= 0 {
			return errResult("%s appears to be a binary file", input.Path)
		}

		lineNo++
		if lineNo < offset {
			continue
		}
		if linesReturned >= limit {
			more = true
			break
		}

		entry := fmt.Sprintf("%4d | %s\n", lineNo, raw)
		if b.Len()+len(entry) > maxToolOutputBytes {
			if linesReturned == 0 {
				n := min(len(raw), max(0, maxToolOutputBytes-16))
				for n > 0 && !utf8.RuneStart(raw[n]) {
					n--
				}
				fmt.Fprintf(&b, "%4d | %s...\n", lineNo, raw[:n])
				linesReturned++
			}
			more = true
			break
		}
		b.WriteString(entry)
		linesReturned++
	}
	if err := scanner.Err(); err != nil {
		return errResult("failed to read %s: %v", input.Path, err)
	}
	if lineNo == 0 {
		return okResult(input.Path, fmt.Sprintf("[%s: empty file]", input.Path))
	}
	if linesReturned == 0 && offset > lineNo {
		return errResult("%s has %d lines; offset %d is past end of file", input.Path, lineNo, offset)
	}

	suffix := ""
	if more {
		suffix = "; more lines follow"
	}
	header := fmt.Sprintf("[%s: lines %d-%d%s]\n", input.Path, offset, offset+linesReturned-1, suffix)
	return okResult(input.Path, header+b.String())
}
