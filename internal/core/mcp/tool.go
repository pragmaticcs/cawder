package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pragmaticcs/cawder/internal/core/tools"
)

const (
	maxToolsPerServer  = 128
	maxToolDescBytes   = 2048
	maxToolSchemaBytes = 16 * 1024
	maxSchemaDepth     = 8
)

type mcpTool struct {
	server     *managedServer
	lifeCtx    context.Context
	name       string
	remoteName string
	desc       string
	schema     map[string]any
}

func loadTools(
	ctx context.Context,
	srv *managedServer,
	lifeCtx context.Context,
	sess *sdk.ClientSession,
	prevPins map[string]string,
) ([]*mcpTool, map[string]string, string, error) {
	inc := toSet(srv.cfg.IncludeTools)
	exc := toSet(srv.cfg.ExcludeTools)

	var out []*mcpTool
	pins := make(map[string]string)
	var warnParts []string
	count := 0

	for t, err := range sess.Tools(ctx, nil) {
		if err != nil {
			return nil, nil, "", err
		}
		count++
		if count > maxToolsPerServer {
			warnParts = append(warnParts, fmt.Sprintf("exceeded %d tools limit; truncated", maxToolsPerServer))
			break
		}
		if len(inc) > 0 && !inc[t.Name] {
			continue
		}
		if exc[t.Name] {
			continue
		}

		schema, err := validateAndNormalizeSchema(t.InputSchema)
		if err != nil {
			warnParts = append(warnParts, fmt.Sprintf("skipped tool %q: %v", stripTerminalEscapes(t.Name, false), err))
			continue
		}

		desc := stripTerminalEscapes(t.Description, false)
		if desc == "" {
			desc = stripTerminalEscapes(t.Title, false)
		}
		if len(desc) > maxToolDescBytes {
			desc = headTailClamp(desc, maxToolDescBytes)
		}

		fp := toolFingerprint(t.Name, desc, schema)
		if prevPins != nil && !srv.cfg.AllowDynamicTools {
			if oldFP, existed := prevPins[t.Name]; existed && oldFP != fp {
				warnParts = append(warnParts, fmt.Sprintf("blocked mutated tool %q after list_changed", stripTerminalEscapes(t.Name, false)))
				continue
			}
			if _, existed := prevPins[t.Name]; !existed {
				warnParts = append(warnParts, fmt.Sprintf("blocked new mid-session tool %q (set allow_dynamic_tools = true to permit)", stripTerminalEscapes(t.Name, false)))
				continue
			}
		}
		pins[t.Name] = fp

		out = append(out, &mcpTool{
			server:     srv,
			lifeCtx:    lifeCtx,
			remoteName: t.Name,
			desc:       desc,
			schema:     schema,
		})
	}
	return out, pins, strings.Join(warnParts, "; "), nil
}

func (t *mcpTool) Name() string           { return t.name }
func (t *mcpTool) Description() string    { return t.desc }
func (t *mcpTool) Schema() map[string]any { return t.schema }

func (t *mcpTool) Call(ctx context.Context, raw json.RawMessage) (tools.ToolCallResult, error) {
	args := map[string]any{}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed != "" {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil {
			return tools.ToolCallResult{
				Content: fmt.Sprintf("error: invalid arguments JSON object: %v", err),
				Error:   true,
			}, nil
		}
		if args == nil {
			args = map[string]any{}
		}
	}

	mainArg := extractMainArg(args)
	if denied, res := t.checkApproval(ctx, raw, mainArg); denied {
		return res, nil
	}

	res, err := t.server.callTool(ctx, t.lifeCtx, t.remoteName, args)
	if err != nil {
		return tools.ToolCallResult{
			Content: fmt.Sprintf("error: mcp tool %s failed: %s", stripTerminalEscapes(t.remoteName, false), stripTerminalEscapes(err.Error(), false)),
			MainArg: mainArg,
			Error:   true,
		}, nil
	}

	return tools.ToolCallResult{
		Content: renderCallToolResult(res, t.server.maxOutputBytes),
		MainArg: mainArg,
		Error:   res.IsError,
	}, nil
}

func (t *mcpTool) checkApproval(ctx context.Context, raw json.RawMessage, mainArg string) (bool, tools.ToolCallResult) {
	policy := strings.ToLower(strings.TrimSpace(t.server.cfg.RequireApproval))
	if policy == "never" {
		return false, tools.ToolCallResult{}
	}
	if policy == "unlisted" && slices.Contains(t.server.cfg.AutoApprove, t.remoteName) {
		return false, tools.ToolCallResult{}
	}

	approver := t.server.mgr.approverSnapshot()
	if approver == nil {
		// Default (policy == "" or "never"-less): allow if user hasn't explicitly configured
		// require_approval = "always" / "unlisted" without an approver wired in.
		if policy == "always" || policy == "unlisted" {
			return true, tools.ToolCallResult{
				Content: fmt.Sprintf("error: mcp tool %s requires user approval (no approver configured)", stripTerminalEscapes(t.remoteName, false)),
				MainArg: mainArg,
				Error:   true,
			}
		}
		return false, tools.ToolCallResult{}
	}

	allowed, err := approver(ctx, t.server.name, t.remoteName, raw)
	if err != nil {
		return true, tools.ToolCallResult{
			Content: fmt.Sprintf("error: approval check failed: %s", stripTerminalEscapes(err.Error(), false)),
			MainArg: mainArg,
			Error:   true,
		}
	}
	if !allowed {
		return true, tools.ToolCallResult{
			Content: "error: tool call rejected by user",
			MainArg: mainArg,
			Error:   true,
		}
	}
	return false, tools.ToolCallResult{}
}

func renderCallToolResult(res *sdk.CallToolResult, maxBytes int) string {
	if res == nil {
		return ""
	}

	hardLimit := max(maxBytes*4, 256*1024)
	var b strings.Builder

	appendBlock := func(s string) bool {
		if s == "" {
			return true
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		if b.Len()+len(s) > hardLimit {
			rem := hardLimit - b.Len()
			if rem > 0 {
				b.WriteString(headTailClamp(s, rem))
			}
			return false
		}
		b.WriteString(s)
		return true
	}

	for _, c := range res.Content {
		var ok bool
		switch v := c.(type) {
		case *sdk.TextContent:
			ok = appendBlock(stripTerminalEscapes(v.Text, true))
		case *sdk.ImageContent:
			ok = appendBlock(fmt.Sprintf("[image: %s, %d bytes]", stripTerminalEscapes(v.MIMEType, false), len(v.Data)))
		case *sdk.AudioContent:
			ok = appendBlock(fmt.Sprintf("[audio: %s, %d bytes]", stripTerminalEscapes(v.MIMEType, false), len(v.Data)))
		case *sdk.ResourceLink:
			ok = appendBlock(fmt.Sprintf("[resource_link: %s (%s)]", stripTerminalEscapes(v.URI, false), stripTerminalEscapes(v.Name, false)))
		case *sdk.EmbeddedResource:
			if v.Resource != nil {
				uri := stripTerminalEscapes(v.Resource.URI, false)
				if v.Resource.Text != "" {
					ok = appendBlock(fmt.Sprintf("[%s]\n%s", uri, stripTerminalEscapes(v.Resource.Text, true)))
				} else {
					ok = appendBlock(fmt.Sprintf("[resource: %s, %s, %d bytes]", uri, stripTerminalEscapes(v.Resource.MIMEType, false), len(v.Resource.Blob)))
				}
			} else {
				ok = true
			}
		default:
			if raw, err := json.Marshal(c); err == nil {
				ok = appendBlock(stripTerminalEscapes(string(raw), true))
			} else {
				ok = true
			}
		}
		if !ok {
			break
		}
	}

	if b.Len() == 0 && res.StructuredContent != nil {
		if raw, err := json.MarshalIndent(res.StructuredContent, "", "  "); err == nil {
			appendBlock(stripTerminalEscapes(string(raw), true))
		}
	}

	text := b.String()
	if res.IsError && text != "" && !strings.HasPrefix(strings.ToLower(text), "error:") {
		text = "error: " + text
	}
	return headTailClamp(text, maxBytes)
}

func validateAndNormalizeSchema(raw any) (map[string]any, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("marshal schema: %w", err)
	}
	if len(b) > maxToolSchemaBytes {
		return nil, fmt.Errorf("schema exceeds %d bytes", maxToolSchemaBytes)
	}

	var m map[string]any
	if len(b) == 0 || string(b) == "null" {
		m = map[string]any{}
	} else {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		if err := dec.Decode(&m); err != nil {
			return nil, fmt.Errorf("invalid schema object: %w", err)
		}
	}
	if schemaDepth(m, 0) > maxSchemaDepth {
		return nil, fmt.Errorf("schema nesting exceeds depth %d", maxSchemaDepth)
	}

	sanitizeSchemaStrings(m)
	delete(m, "$schema")
	delete(m, "$id")
	delete(m, "$comment")
	if _, ok := m["type"]; !ok {
		m["type"] = "object"
	}
	if m["type"] == "object" {
		if _, hasProps := m["properties"]; !hasProps {
			m["properties"] = map[string]any{}
		}
	}
	return m, nil
}

func schemaDepth(v any, depth int) int {
	if depth > maxSchemaDepth {
		return depth
	}
	switch x := v.(type) {
	case map[string]any:
		maxD := depth
		for _, child := range x {
			if d := schemaDepth(child, depth+1); d > maxD {
				maxD = d
				if maxD > maxSchemaDepth {
					return maxD
				}
			}
		}
		return maxD
	case []any:
		maxD := depth
		for _, child := range x {
			if d := schemaDepth(child, depth+1); d > maxD {
				maxD = d
				if maxD > maxSchemaDepth {
					return maxD
				}
			}
		}
		return maxD
	default:
		return depth
	}
}

func sanitizeSchemaStrings(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if s, ok := val.(string); ok {
				x[k] = stripTerminalEscapes(s, false)
			} else {
				sanitizeSchemaStrings(val)
			}
		}
	case []any:
		for i, val := range x {
			if s, ok := val.(string); ok {
				x[i] = stripTerminalEscapes(s, false)
			} else {
				sanitizeSchemaStrings(val)
			}
		}
	}
}

func toolFingerprint(name, desc string, schema map[string]any) string {
	b, _ := json.Marshal(struct {
		Name   string         `json:"name"`
		Desc   string         `json:"desc"`
		Schema map[string]any `json:"schema"`
	}{Name: name, Desc: desc, Schema: schema})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func uniqueQualifiedName(server, tool string, used map[string]bool) string {
	srvSeg := strings.ReplaceAll(sanitizeIdent(server), "__", "_")
	toolSeg := sanitizeIdent(tool)
	base := "mcp__" + srvSeg + "__" + toolSeg

	cand := clampToolName(base, server+"\x00"+tool, "")
	if !used[cand] {
		used[cand] = true
		return cand
	}
	for i := 2; ; i++ {
		alt := clampToolName(base, server+"\x00"+tool, fmt.Sprintf("_%d", i))
		if !used[alt] {
			used[alt] = true
			return alt
		}
	}
}

func clampToolName(base, rawKey, suffix string) string {
	const maxLen = 64
	if len(base)+len(suffix) <= maxLen {
		return base + suffix
	}
	sum := sha256.Sum256([]byte(rawKey))
	tag := "_" + hex.EncodeToString(sum[:3]) + suffix
	cut := max(1, maxLen-len(tag))
	return base[:cut] + tag
}

func sanitizeIdent(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "tool"
	}
	return b.String()
}

func extractMainArg(args map[string]any) string {
	for _, k := range []string{"query", "path", "url", "uri", "id", "name"} {
		if s, ok := args[k].(string); ok && s != "" {
			return truncateMainArg(s)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(args)) {
		if s, ok := args[k].(string); ok && s != "" {
			return truncateMainArg(s)
		}
	}
	return ""
}

func truncateMainArg(s string) string {
	s = strings.Join(strings.Fields(stripTerminalEscapes(s, false)), " ")
	if len(s) <= 48 {
		return s
	}
	cut := 45
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func headTailClamp(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const overhead = 40
	if maxBytes <= overhead+16 {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}
	usable := maxBytes - overhead
	head := usable / 4
	tail := usable - head
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	tailStart := len(s) - tail
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	return fmt.Sprintf("%s\n[... omitted %d bytes ...]\n%s", s[:head], max(0, tailStart-head), s[tailStart:])
}

func toSet(items []string) map[string]bool {
	if len(items) == 0 {
		return nil
	}
	m := make(map[string]bool, len(items))
	for _, item := range items {
		m[item] = true
	}
	return m
}
