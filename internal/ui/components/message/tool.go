package message

import (
	"encoding/json"
	"fmt"
	"strings"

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
			Name:   name,
			Status: ToolStatusRunning,
		},
	}
}

func (m *Model) AppendToolDelta(name, delta string) {
	if name != "" && m.Tool.Name == "" {
		m.Tool.Name = name
	}
	m.Tool.ArgBytes += len(delta)
	if len(m.Tool.argHead) < maxToolPreviewBytes && delta != "" {
		room := maxToolPreviewBytes - len(m.Tool.argHead)
		if len(delta) > room {
			delta = delta[:room]
		}
		m.Tool.argHead += delta
		if m.Tool.MainArg == "" {
			m.Tool.MainArg = extractMainArgPreview(m.Tool.argHead)
		}
	}
	m.rendered = ""
}

func (m *Model) CompleteToolCall(name, mainArg, result string, isError bool) {
	if name != "" && m.Tool.Name == "" {
		m.Tool.Name = name
	}
	if mainArg != "" {
		m.Tool.MainArg = mainArg
	} else if m.Tool.MainArg == "" && m.Tool.argHead != "" {
		m.Tool.MainArg = extractMainArgPreview(m.Tool.argHead)
	}
	m.Tool.Result = result
	if isError {
		m.Tool.Status = ToolStatusError
	} else {
		m.Tool.Status = ToolStatusDone
	}
	m.rendered = ""
}

func (t ToolInfo) View(width int) string {
	name := t.Name
	if name == "" {
		name = "tool"
	}

	header := fmt.Sprintf("%s(%s)", name, t.MainArg)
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
		body := truncateToolResult(t.Result)
		if body == "" {
			return head
		}
		w := max(width-styles.ToolErrorResultStyle.GetHorizontalBorderSize(), 1)
		return head + "\n" + styles.ToolErrorResultStyle.Width(w).Render(body)

	default:
		head := styles.ToolCallStyle.Render(header)
		body := truncateToolResult(t.Result)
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
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) == nil {
		for _, k := range []string{"path", "command", "query"} {
			if s, ok := m[k].(string); ok && s != "" {
				return s
			}
		}
	}
	for _, k := range []string{`"path"`, `"command"`, `"query"`} {
		idx := strings.Index(raw, k)
		if idx < 0 {
			continue
		}
		rest := raw[idx+len(k):]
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
			return val
		}
	}
	return ""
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
