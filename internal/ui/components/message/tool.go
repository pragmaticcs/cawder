package message

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/pragmaticcs/cawder/internal/ui/styles"
)

const (
	maxToolPreviewBytes = 512
	maxToolDisplayLines = 16
)

type ToolInfo struct {
	CallID   string
	Name     string
	MainArg  string
	Result   string
	Status   ToolStatus
	ArgBytes int

	argHead string
}

func NewToolCall(id, name string) Model {
	return Model{
		Type: MessageToolCall,
		Tool: ToolInfo{
			CallID: id,
			Name:   sanitizeToolText(name, false),
			Status: ToolStatusRunning,
		},
	}
}

func (m *Model) AppendToolDelta(name, delta string) {
	if name != "" && m.Tool.Name == "" {
		m.Tool.Name = sanitizeToolText(name, false)
	}
	m.Tool.ArgBytes += len(delta)
	if len(m.Tool.argHead) < maxToolPreviewBytes && delta != "" {
		room := maxToolPreviewBytes - len(m.Tool.argHead)
		if len(delta) > room {
			delta = delta[:room]
		}
		m.Tool.argHead += delta
		if m.Tool.MainArg == "" {
			m.Tool.MainArg = sanitizeToolText(extractMainArgPreview(m.Tool.argHead), false)
		}
	}
	m.rendered = ""
}

func (m *Model) CompleteToolCall(name, mainArg, result string, isError bool) {
	if name != "" && m.Tool.Name == "" {
		m.Tool.Name = sanitizeToolText(name, false)
	}
	if mainArg != "" {
		m.Tool.MainArg = sanitizeToolText(mainArg, false)
	} else if m.Tool.MainArg == "" && m.Tool.argHead != "" {
		m.Tool.MainArg = sanitizeToolText(extractMainArgPreview(m.Tool.argHead), false)
	}
	m.Tool.Result = sanitizeToolText(result, true)
	if isError {
		m.Tool.Status = ToolStatusError
	} else {
		m.Tool.Status = ToolStatusDone
	}
	m.rendered = ""
}

func (t ToolInfo) View(width int) string {
	name := sanitizeToolText(t.Name, false)
	if name == "" {
		name = "tool"
	}
	mainArg := sanitizeToolText(t.MainArg, false)

	header := fmt.Sprintf("%s(%s)", name, mainArg)
	switch t.Status {
	case ToolStatusRunning:
		if t.ArgBytes > 0 {
			header += " · " + formatBytes(t.ArgBytes) + "..."
		} else {
			header += "..."
		}
		return styles.ToolCallPendingStyle.Render(header)

	case ToolStatusError:
		head := styles.ToolCallErrorStyle.Render(header)
		body := truncateToolResult(sanitizeToolText(t.Result, true))
		if body == "" {
			return head
		}
		w := max(width-styles.ToolErrorResultStyle.GetHorizontalBorderSize(), 1)
		return head + "\n" + styles.ToolErrorResultStyle.Width(w).Render(body)

	default:
		head := styles.ToolCallStyle.Render(header)
		body := truncateToolResult(sanitizeToolText(t.Result, true))
		if body == "" {
			return head
		}
		w := max(width-styles.ToolResultStyle.GetHorizontalBorderSize(), 1)
		return head + "\n" + styles.ToolResultStyle.Width(w).Render(body)
	}
}

func truncateToolResult(s string) string {
	s = strings.TrimRight(s, "\r\n")
	if strings.TrimSpace(s) == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= maxToolDisplayLines {
		return s
	}
	omitted := len(lines) - maxToolDisplayLines
	return strings.Join(lines[:maxToolDisplayLines], "\n") +
		fmt.Sprintf("\n[... %d more lines]", omitted)
}

func formatBytes(n int) string {
	if n >= 1024 {
		return fmt.Sprintf("%.1f KB", float64(n)/1024.0)
	}
	return fmt.Sprintf("%d B", n)
}

func extractMainArgPreview(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	previewKeys := []string{"task", "path", "command", "query", "url", "uri", "id", "name"}
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) == nil {
		for _, k := range previewKeys {
			if s, ok := m[k].(string); ok && s != "" {
				if k == "task" {
					return clampArgPreview(s, 48)
				}
				return s
			}
		}
	}
	for _, k := range previewKeys {
		quotedKey := `"` + k + `"`
		idx := strings.Index(raw, quotedKey)
		if idx < 0 {
			continue
		}
		rest := raw[idx+len(quotedKey):]
		colon := strings.IndexByte(rest, ':')
		if colon < 0 {
			continue
		}
		rest = strings.TrimLeft(rest[colon+1:], " \t\r\n")
		if len(rest) == 0 || rest[0] != '"' {
			continue
		}
		val, ok := readPartialJSONString(rest[1:])
		if ok && val != "" {
			if k == "task" {
				return clampArgPreview(val, 48)
			}
			return val
		}
	}
	return ""
}

func clampArgPreview(s string, maxBytes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxBytes {
		return s
	}
	cut := max(0, maxBytes-3)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func readPartialJSONString(s string) (string, bool) {
	var b strings.Builder
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if esc {
			esc = false
			b.WriteByte(c)
			continue
		}
		if c == '\\' {
			esc = true
			continue
		}
		if c == '"' {
			return b.String(), true
		}
		b.WriteByte(c)
	}
	return "", false
}

func sanitizeToolText(s string, keepNewlines bool) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))

	for i := 0; i < len(s); {
		c := s[i]
		if c == 0x1b {
			i = skipToolEscape(s, i+1)
			continue
		}
		if c == 0x9b {
			i = skipToolCSI(s, i+1)
			continue
		}
		if c == 0x9d {
			i = skipToolOSC(s, i+1)
			continue
		}
		if c < 0x20 {
			if keepNewlines && (c == '\n' || c == '\t') {
				b.WriteByte(c)
			} else if !keepNewlines && (c == '\t' || c == '\n' || c == '\r') {
				b.WriteByte(' ')
			}
			i++
			continue
		}
		if c == 0x7f {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if (r >= 0x80 && r <= 0x9f) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			i += size
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

func skipToolEscape(s string, i int) int {
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '[':
		return skipToolCSI(s, i+1)
	case ']':
		return skipToolOSC(s, i+1)
	case 'P', 'X', '^', '_':
		for i < len(s) {
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
			i++
		}
		return len(s)
	default:
		for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
			i++
		}
		if i < len(s) {
			i++
		}
		return i
	}
}

func skipToolCSI(s string, i int) int {
	for i < len(s) {
		b := s[i]
		i++
		if b >= 0x40 && b <= 0x7e {
			return i
		}
	}
	return len(s)
}

func skipToolOSC(s string, i int) int {
	for i < len(s) {
		if s[i] == 0x07 {
			return i + 1
		}
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
			return i + 2
		}
		i++
	}
	return len(s)
}
