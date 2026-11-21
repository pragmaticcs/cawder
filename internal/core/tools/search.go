package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
)

const (
	maxSearchResults   = 100
	maxSearchLineBytes = 10 * 1024 * 1024
)

type SearchTool struct{ sb *Sandbox }

func NewSearchTool(sb *Sandbox) *SearchTool { return &SearchTool{sb: sb} }

func (t *SearchTool) Name() string { return "search" }

func (t *SearchTool) Description() string {
	return "Search files recursively for a literal substring. Returns file:line:text."
}

func (t *SearchTool) Schema() map[string]any {
	return schemaObject(map[string]any{
		"query": schemaProp("string", "Literal text to find."),
		"path":  schemaProp("string", "File or directory relative to the working directory. Defaults to '.'."),
	}, "query")
}

func (t *SearchTool) Call(ctx context.Context, args json.RawMessage) (ToolCallResult, error) {
	var input struct {
		Query string `json:"query"`
		Path  string `json:"path"`
	}
	if res, ok := decodeArgs(ctx, args, &input); !ok {
		return res, nil
	}
	if input.Query == "" {
		return errResult("query is required")
	}

	root := input.Path
	if root == "" {
		root = "."
	}
	rel, err := t.sb.Resolve(root)
	if err != nil {
		return errResult("%v", err)
	}
	info, err := t.sb.Stat(root)
	if err != nil {
		return errResult("failed to access %s: %v", root, err)
	}

	slashRel := filepath.ToSlash(rel)
	fsys := t.sb.FS()

	var b strings.Builder
	matches := 0
	truncated := false

	scanOne := func(fsPath string) {
		f, err := fsys.Open(fsPath)
		if err != nil {
			return
		}
		defer f.Close()

		displayPath := fsPath
		if info.IsDir() && slashRel != "." {
			displayPath = strings.TrimPrefix(fsPath, slashRel+"/")
		}
		displayPath = filepath.FromSlash(displayPath)

		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), maxSearchLineBytes)
		lineNo := 0
		for scanner.Scan() {
			raw := scanner.Bytes()
			if bytes.IndexByte(raw, 0) >= 0 {
				return
			}
			lineNo++
			line := string(raw)
			if !strings.Contains(line, input.Query) {
				continue
			}
			entry := fmt.Sprintf("%s:%d:%s\n", displayPath, lineNo, line)
			if matches >= maxSearchResults || b.Len()+len(entry) > maxToolOutputBytes {
				truncated = true
				return
			}
			b.WriteString(entry)
			matches++
		}
	}

	if !info.IsDir() {
		scanOne(slashRel)
	} else {
		walkErr := fs.WalkDir(fsys, slashRel, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if p == slashRel {
					return err
				}
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if d.IsDir() {
				if p != slashRel {
					switch d.Name() {
					case ".git", ".hg", ".svn", "node_modules", "vendor", ".venv", "__pycache__":
						return fs.SkipDir
					}
				}
				return nil
			}
			if d.Type().IsRegular() {
				scanOne(p)
				if truncated {
					return fs.SkipAll
				}
			}
			return nil
		})
		if walkErr != nil {
			if ctx.Err() != nil {
				return errResult("operation cancelled")
			}
			return errResult("failed to walk %s: %v", root, walkErr)
		}
	}

	if ctx.Err() != nil {
		return errResult("operation cancelled")
	}
	if matches == 0 {
		return okResult(root, fmt.Sprintf("no matches for %q", input.Query))
	}
	if truncated {
		fmt.Fprintf(&b, "[results truncated at %d matches or %d bytes]", maxSearchResults, maxToolOutputBytes)
	}
	return okResult(root, b.String())
}
