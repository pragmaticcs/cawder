package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/pragmaticcs/cawder/internal/core/config"
	mcpclient "github.com/pragmaticcs/cawder/internal/core/mcp"
	"github.com/pragmaticcs/cawder/internal/ui/styles"
)

type confirmKind int

const (
	confirmProjectMCP confirmKind = iota
	confirmMCPTool
)

type approvalRequest struct {
	ctx        context.Context
	server     string
	remoteTool string
	argsPretty string
	replyCh    chan bool
}

func (r *approvalRequest) respond(allow bool) {
	if r == nil || r.replyCh == nil {
		return
	}
	select {
	case r.replyCh <- allow:
	default:
	}
}

type approvalBridge struct {
	reqCh    chan approvalRequest
	closedCh chan struct{}

	closeOnce    sync.Once
	mu           sync.RWMutex
	sessionAllow map[string]bool
}

func newApprovalBridge() *approvalBridge {
	return &approvalBridge{
		reqCh:        make(chan approvalRequest),
		closedCh:     make(chan struct{}),
		sessionAllow: make(map[string]bool),
	}
}

func (b *approvalBridge) Close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		close(b.closedCh)
	})
}

func (b *approvalBridge) AllowForSession(server, remoteTool string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.sessionAllow[server+"\x00"+remoteTool] = true
	b.mu.Unlock()
}

func (b *approvalBridge) ClearSessionAllows() {
	if b == nil {
		return
	}
	b.mu.Lock()
	clear(b.sessionAllow)
	b.mu.Unlock()
}

func (b *approvalBridge) Approve(ctx context.Context, server, remoteTool string, raw json.RawMessage) (bool, error) {
	if b == nil {
		return false, errors.New("approval bridge unavailable")
	}
	b.mu.RLock()
	allowed := b.sessionAllow[server+"\x00"+remoteTool]
	b.mu.RUnlock()
	if allowed {
		return true, nil
	}

	req := approvalRequest{
		ctx:        ctx,
		server:     server,
		remoteTool: remoteTool,
		argsPretty: formatApprovalArgs(raw),
		replyCh:    make(chan bool, 1),
	}

	select {
	case b.reqCh <- req:
	case <-ctx.Done():
		return false, ctx.Err()
	case <-b.closedCh:
		return false, errors.New("ui closed")
	}

	select {
	case ok := <-req.replyCh:
		return ok, nil
	case <-ctx.Done():
		return false, ctx.Err()
	case <-b.closedCh:
		return false, errors.New("ui closed")
	}
}

type confirmState struct {
	kind    confirmKind
	title   string
	body    string
	hint    string
	toolReq *approvalRequest
}

type mcpReadyMsg struct {
	mgr      *mcpclient.Manager
	statuses []mcpclient.ServerStatus
}

type mcpApprovalMsg struct {
	req approvalRequest
}

func startAndAwaitMCP(mgr *mcpclient.Manager, bridge *approvalBridge) tea.Cmd {
	if mgr == nil {
		return nil
	}
	mgr.Start()
	return func() tea.Msg {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if bridge != nil {
			go func() {
				select {
				case <-bridge.closedCh:
					cancel()
				case <-ctx.Done():
				}
			}()
		}
		_ = mgr.WaitReady(ctx)
		return mcpReadyMsg{
			mgr:      mgr,
			statuses: mgr.Statuses(),
		}
	}
}

func toggleMCPServerCmd(mgr *mcpclient.Manager, name string, enable bool) tea.Cmd {
	if mgr == nil || !mgr.RequestEnabled(name, enable) {
		return nil
	}
	return func() tea.Msg {
		_ = mgr.ApplyEnabled(name)
		return mcpReadyMsg{
			mgr:      mgr,
			statuses: mgr.Statuses(),
		}
	}
}

func listenForMCPApprovals(bridge *approvalBridge) tea.Cmd {
	if bridge == nil {
		return nil
	}
	return func() tea.Msg {
		select {
		case req := <-bridge.reqCh:
			return mcpApprovalMsg{req: req}
		case <-bridge.closedCh:
			return nil
		}
	}
}

func mcpServerTitle(s mcpclient.ServerStatus) string {
	name := sanitizeUI(s.Name, false)
	switch {
	case !s.Enabled:
		return fmt.Sprintf("%s (disabled)", name)
	case s.Connecting:
		return fmt.Sprintf("%s (connecting...)", name)
	case s.Connected:
		return fmt.Sprintf("%s (connected)", name)
	default:
		return fmt.Sprintf("! %s (error)", name)
	}
}

func mcpServerDesc(s mcpclient.ServerStatus) string {
	switch {
	case !s.Enabled:
		return "press enter to enable"
	case s.Connecting:
		return "starting server..."
	case s.Error != "":
		return sanitizeUI(s.Error, false)
	default:
		return fmt.Sprintf("%d tools loaded · press enter to disable", s.ToolCount)
	}
}

func summarizeMCPStatuses(statuses []mcpclient.ServerStatus) string {
	if len(statuses) == 0 {
		return ""
	}
	enabled, connecting, connected, failed, toolsTotal := 0, 0, 0, 0, 0
	for _, s := range statuses {
		if !s.Enabled {
			continue
		}
		enabled++
		if s.Connecting {
			connecting++
		} else if s.Connected {
			connected++
			toolsTotal += s.ToolCount
		} else if s.Error != "" {
			failed++
		}
	}
	if enabled == 0 {
		return fmt.Sprintf("mcp: 0/%d on", len(statuses))
	}
	if connecting > 0 {
		return fmt.Sprintf("mcp: %d connecting", connecting)
	}
	if failed > 0 {
		return fmt.Sprintf("mcp: %d/%d (%d err)", connected, enabled, failed)
	}
	return fmt.Sprintf("mcp: %d/%d (%d tools)", connected, enabled, toolsTotal)
}

func newProjectMCPConfirm(servers []string, rawCfg config.MCPConfig) *confirmState {
	var b strings.Builder
	b.WriteString("This repository's .cawder/config.toml declares unapproved MCP server(s):\n")
	for _, name := range servers {
		sc := rawCfg.Servers[name]
		sName := sanitizeUI(name, false)
		switch {
		case sc.Command != "":
			cmdLine := strings.TrimSpace(sc.Command + " " + strings.Join(sc.Args, " "))
			fmt.Fprintf(&b, "  • %s  cmd: %s\n", sName, truncateRunes(sanitizeUI(cmdLine, false), 72))
		case sc.URL != "":
			fmt.Fprintf(&b, "  • %s  url: %s\n", sName, truncateRunes(sanitizeUI(sc.URL, false), 72))
		default:
			fmt.Fprintf(&b, "  • %s\n", sName)
		}
	}
	return &confirmState{
		kind:  confirmProjectMCP,
		title: "Untrusted Project MCP Configuration",
		body:  strings.TrimRight(b.String(), "\n"),
		hint:  "[y] trust & start for this repo   [n/esc] keep disabled",
	}
}

func newToolConfirm(req *approvalRequest) *confirmState {
	var b strings.Builder
	fmt.Fprintf(&b, "Server: %s\nTool:   %s",
		sanitizeUI(req.server, false),
		sanitizeUI(req.remoteTool, false),
	)
	if req.argsPretty != "" {
		fmt.Fprintf(&b, "\nArgs:\n%s", req.argsPretty)
	}
	return &confirmState{
		kind:    confirmMCPTool,
		title:   "Approve Unsandboxed MCP Tool Call",
		body:    b.String(),
		hint:    "[y] allow once   [a] allow for session   [n/esc] deny",
		toolReq: req,
	}
}

func (m Model) confirmView(innerW int) string {
	if m.confirm == nil {
		return ""
	}
	boxW := max(innerW-styles.InputStyle.GetHorizontalBorderSize(), 1)
	title := styles.WarnStyle.Render(m.confirm.title)
	body := clampLines(m.confirm.body, 10, boxW)
	hint := styles.StatusStyle.Render(truncateRunes(m.confirm.hint, boxW))
	inner := lipgloss.JoinVertical(lipgloss.Left, title, "", body, "", hint)

	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(styles.ColorWarn).
		Padding(0, 1).
		Width(boxW).
		Render(inner)
}

func formatApprovalArgs(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "{}" {
		return "{}"
	}
	var pretty any
	if err := json.Unmarshal([]byte(trimmed), &pretty); err == nil {
		if b, err := json.MarshalIndent(pretty, "", "  "); err == nil {
			return clampLines(sanitizeUI(string(b), true), 6, 100)
		}
	}
	return clampLines(sanitizeUI(trimmed, true), 6, 100)
}

func clampLines(s string, maxLines, maxCols int) string {
	lines := strings.Split(strings.TrimRight(s, "\r\n"), "\n")
	if len(lines) > maxLines {
		omitted := len(lines) - maxLines
		lines = append(lines[:maxLines], fmt.Sprintf("... (%d more lines)", omitted))
	}
	for i := range lines {
		lines[i] = truncateRunes(lines[i], max(maxCols, 1))
	}
	return strings.Join(lines, "\n")
}

// sanitizeUI strips ANSI/CSI/OSC/DCS escape sequences, bidi overrides,
// and unsafe C0/C1 control characters before BubbleTea / lipgloss rendering.
func sanitizeUI(s string, keepNewlines bool) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))

	for i := 0; i < len(s); {
		c := s[i]
		if c == 0x1b {
			i = skipUIEscape(s, i+1)
			continue
		}
		if c == 0x9b {
			i = skipUICSI(s, i+1)
			continue
		}
		if c == 0x9d {
			i = skipUIOSC(s, i+1)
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

func skipUIEscape(s string, i int) int {
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '[':
		return skipUICSI(s, i+1)
	case ']':
		return skipUIOSC(s, i+1)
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

func skipUICSI(s string, i int) int {
	for i < len(s) {
		b := s[i]
		i++
		if b >= 0x40 && b <= 0x7e {
			return i
		}
	}
	return len(s)
}

func skipUIOSC(s string, i int) int {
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
