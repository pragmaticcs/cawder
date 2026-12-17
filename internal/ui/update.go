package ui

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/pragmaticcs/cawder/internal/core"
	"github.com/pragmaticcs/cawder/internal/core/config"
	mcpclient "github.com/pragmaticcs/cawder/internal/core/mcp"
	"github.com/pragmaticcs/cawder/internal/core/memory"
	"github.com/pragmaticcs/cawder/internal/ui/components/chat"
	"github.com/pragmaticcs/cawder/internal/ui/components/input"
	"github.com/pragmaticcs/cawder/internal/ui/components/message"
	"github.com/pragmaticcs/cawder/internal/ui/components/picker"
	"github.com/pragmaticcs/cawder/internal/ui/keys"
)

type timerTickMsg time.Time

func tickTimer() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(t time.Time) tea.Msg {
		return timerTickMsg(t)
	})
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m = m.recalcLayout()
		return m, nil

	case timerTickMsg:
		if m.responding {
			m.elapsed = time.Since(m.startTime)
			cmds = append(cmds, tickTimer())
		}

	case mcpReadyMsg:
		if msg.mgr == m.mcp {
			m.mcpSummary = summarizeMCPStatuses(msg.statuses)
			if m.agent != nil {
				m.agent.WithMCP(m.mcp)
				m.tokenCount = m.agent.TokenCount()
			}
			var listCmd tea.Cmd
			if m.mode == TUIModeMCPList {
				listCmd = m.mcpPicker.SetItemsKeepingSelection(msg.statuses, mcpServerTitle, mcpServerDesc)
			}
			m = m.recalcLayout()
			return m, listCmd
		}
		return m, nil

	case mcpApprovalMsg:
		nextListen := listenForMCPApprovals(m.bridge)
		if !m.responding || msg.req.ctx.Err() != nil {
			msg.req.respond(false)
			return m, nextListen
		}
		if m.mode == TUIModeConfirm && m.confirm != nil {
			m.confirmQueue = append(m.confirmQueue, msg.req)
			return m, nextListen
		}
		req := msg.req
		m.confirm = newToolConfirm(&req)
		m.mode = TUIModeConfirm
		m = m.recalcLayout()
		return m, nextListen

	case tea.KeyMsg:
		if m.mode == TUIModeConfirm {
			return m.handleConfirmKey(msg)
		}

		if m.mode == TUIModeChat {
			switch {
			case msg.String() == "ctrl+c":
				m = m.shutdown()
				return m, tea.Quit

			case key.Matches(msg, keys.Keys.Quit):
				if m.responding {
					var cmd tea.Cmd
					m = m.cancelRun()
					m.chat, cmd = m.chat.Update(chat.ChatEventAgentDone{})
					return m, cmd
				}
				m = m.shutdown()
				return m, tea.Quit

			case key.Matches(msg, keys.Keys.Send):
				prompt := m.input.Value()
				if m.responding || strings.TrimSpace(prompt) == "" {
					return m, nil
				}
				m.statusMsg = ""
				m.needTokenSync = false

				var cmd tea.Cmd
				m.chat, cmd = m.chat.Update(chat.ChatEventUserMessage{Content: prompt})
				cmds = append(cmds, cmd)

				m.input, cmd = m.input.Update(input.ClearMsg{})
				cmds = append(cmds, cmd)

				if m.agent == nil {
					newSession, err := m.sessions.Create()
					if err != nil {
						var errCmd tea.Cmd
						m, errCmd = m.reportError(fmt.Errorf("create session: %w", err))
						cmds = append(cmds, errCmd)
						return m, tea.Batch(cmds...)
					}
					m.agent = m.newAgent(newSession)
					m.tokenCount = m.agent.TokenCount()
				}

				m = m.cancelRun()
				m.runID++
				ctx, cancel := context.WithCancel(context.Background())
				m.cancel = cancel
				m.responding = true
				m.startTime = time.Now()
				m.elapsed = 0

				cmds = append(cmds,
					invokeAgent(ctx, m.runID, m.agent, prompt),
					m.spinner.Tick,
					tickTimer(),
				)
				return m, tea.Batch(cmds...)

			case key.Matches(msg, keys.Keys.SelectModel):
				if m.responding {
					return m, nil
				}
				m.mode = TUIModeModelSelect
				innerW, innerH := m.innerSize()
				modelKeys := slices.Sorted(maps.Keys(m.config.Models))
				values := make([]config.AgentModel, 0, len(modelKeys))
				for _, k := range modelKeys {
					values = append(values, m.config.Models[k])
				}
				m.modelPicker = picker.New(
					"Select your model",
					values,
					func(a config.AgentModel) string { return a.Name },
					func(a config.AgentModel) string { return fmt.Sprintf("context: %d", a.Context) },
					innerW,
					innerH,
				)
				return m, nil

			case key.Matches(msg, keys.Keys.SelectSession):
				if m.responding {
					return m, nil
				}
				sessions, err := m.sessions.List()
				if err != nil {
					var errCmd tea.Cmd
					m, errCmd = m.reportError(fmt.Errorf("list sessions: %w", err))
					return m, errCmd
				}
				sessionChoices := make([]SessionItem, 0, len(sessions)+1)
				sessionChoices = append(sessionChoices, SessionItem{
					Title: "Start a new session...",
					IsNew: true,
				})
				for _, meta := range sessions {
					title := meta.Snippet
					if title == "" {
						title = meta.ID
					}
					sessionChoices = append(sessionChoices, SessionItem{
						Title: title,
						Meta:  meta,
						IsNew: false,
					})
				}
				innerW, innerH := m.innerSize()
				m.mode = TUIModeSessionSelect
				m.sessionPicker = picker.New(
					"Resume session",
					sessionChoices,
					func(s SessionItem) string { return s.Title },
					func(s SessionItem) string {
						if s.IsNew {
							return "Create a fresh conversation"
						}
						return fmt.Sprintf("Last modified: %s", s.Meta.ModTime.Format("2006-01-02 15:04:05"))
					},
					innerW,
					innerH,
				)
				return m, nil

			case key.Matches(msg, keys.Keys.MCPStatus):
				if m.responding {
					return m, nil
				}
				innerW, innerH := m.innerSize()
				var statuses []mcpclient.ServerStatus
				if m.mcp != nil {
					statuses = m.mcp.Statuses()
				}
				m.mode = TUIModeMCPList
				m.mcpPicker = picker.New(
					"MCP Servers (enter: toggle, esc: close)",
					statuses,
					mcpServerTitle,
					mcpServerDesc,
					innerW,
					innerH,
				)
				return m, nil
			}
		}

	case agentClosedMsg:
		if msg.runID != m.runID {
			return m, nil
		}
		m = m.clearToolConfirm()
		m.responding = false
		m.agentCh = nil
		if m.cancel != nil {
			m.cancel()
			m.cancel = nil
		}
		if m.agent != nil {
			m.tokenCount = m.agent.TokenCount()
		}
		var cmd tea.Cmd
		m.chat, cmd = m.chat.Update(chat.ChatEventAgentDone{})
		return m, cmd

	case agentMsg:
		if msg.runID != m.runID {
			return m, nil
		}
		var cmd tea.Cmd
		m, cmd = m.handleAgentEvent(msg.event)
		return m, cmd

	case picker.SelectedMsg[config.AgentModel]:
		m.mode = TUIModeChat
		m.selectedModel = msg.Value
		if m.agent != nil {
			m.agent.SetModel(msg.Value)
		}
		return m, m.input.Focus()

	case picker.SelectedMsg[SessionItem]:
		m = m.cancelRun()
		m.bridge.ClearSessionAllows()
		var session *memory.Session
		var err error
		if msg.Value.IsNew {
			session, err = m.sessions.Create()
		} else {
			session, err = m.sessions.Open(msg.Value.Meta.ID)
		}
		if err != nil {
			m.mode = TUIModeChat
			var errCmd tea.Cmd
			m, errCmd = m.reportError(fmt.Errorf("open session: %w", err))
			return m, tea.Batch(errCmd, m.input.Focus())
		}

		if m.agent != nil {
			_ = m.agent.Close()
		}
		m.chat, cmds = m.loadSessionIntoChat(session, cmds)
		m.agent = m.newAgent(session)
		m.tokenCount = m.agent.TokenCount()
		m.mode = TUIModeChat
		cmds = append(cmds, m.input.Focus())
		return m, tea.Batch(cmds...)

	case picker.SelectedMsg[mcpclient.ServerStatus]:
		if m.mcp == nil {
			m.mode = TUIModeChat
			return m, m.input.Focus()
		}
		nextEnabled := !msg.Value.Enabled
		toggleCmd := toggleMCPServerCmd(m.mcp, msg.Value.Name, nextEnabled)
		statuses := m.mcp.Statuses()
		m.mcpSummary = summarizeMCPStatuses(statuses)
		listCmd := m.mcpPicker.SetItemsKeepingSelection(statuses, mcpServerTitle, mcpServerDesc)
		return m, tea.Batch(toggleCmd, listCmd)

	case picker.CancelledMsg:
		m.mode = TUIModeChat
		return m, m.input.Focus()
	}

	var cmd tea.Cmd
	switch m.mode {
	case TUIModeChat:
		m.chat, cmd = m.chat.Update(msg)
		cmds = append(cmds, cmd)

		m.input, cmd = m.input.Update(msg)
		cmds = append(cmds, cmd)

	case TUIModeModelSelect:
		m.modelPicker, cmd = m.modelPicker.Update(msg)
		cmds = append(cmds, cmd)

	case TUIModeSessionSelect:
		m.sessionPicker, cmd = m.sessionPicker.Update(msg)
		cmds = append(cmds, cmd)

	case TUIModeMCPList:
		m.mcpPicker, cmd = m.mcpPicker.Update(msg)
		cmds = append(cmds, cmd)
	}

	if m.responding {
		m.spinner, cmd = m.spinner.Update(msg)
		cmds = append(cmds, cmd)
	}

	return m, tea.Batch(cmds...)
}

func (m Model) handleConfirmKey(msg tea.KeyMsg) (Model, tea.Cmd) {
	if m.confirm == nil {
		m.mode = TUIModeChat
		return m.recalcLayout(), m.input.Focus()
	}

	k := msg.String()
	if k == "ctrl+c" {
		m = m.shutdown()
		return m, tea.Quit
	}

	switch k {
	case "up", "down", "pgup", "pgdown", "ctrl+u", "ctrl+d":
		var cmd tea.Cmd
		m.chat, cmd = m.chat.Update(msg)
		return m, cmd
	}

	switch m.confirm.kind {
	case confirmProjectMCP:
		switch k {
		case "y", "Y":
			if err := config.ApproveProjectMCP(m.config.ConfigDirName(), m.cwd, m.config.RawProjectMCP); err != nil {
				m.statusMsg = fmt.Sprintf("mcp trust error: %v", err)
				m.confirm = nil
				m.mode = TUIModeChat
				return m.recalcLayout(), m.input.Focus()
			}
			if m.config.MCP.ToolTimeoutSeconds == 0 {
				m.config.MCP.ToolTimeoutSeconds = m.config.RawProjectMCP.ToolTimeoutSeconds
			}
			if m.config.MCP.Servers == nil {
				m.config.MCP.Servers = make(map[string]config.MCPServerConfig, len(m.config.RawProjectMCP.Servers))
			}
			for name, srv := range m.config.RawProjectMCP.Servers {
				m.config.MCP.Servers[name] = srv
			}
			m.config.UntrustedMCPServers = nil
			if m.mcp != nil {
				_ = m.mcp.Close()
			}
			m.mcp = mcpclient.NewManager(m.cwd, m.config.MCP)
			m.mcp.SetApprover(m.bridge.Approve)
			m.mcpSummary = summarizeMCPStatuses(m.mcp.Statuses())
			if m.agent != nil {
				m.agent.WithMCP(m.mcp)
			}
			m.confirm = nil
			m.mode = TUIModeChat
			return m.recalcLayout(), tea.Batch(startAndAwaitMCP(m.mcp, m.bridge), m.input.Focus())

		case "n", "N", "esc":
			m.config.UntrustedMCPServers = nil
			m.confirm = nil
			m.mode = TUIModeChat
			return m.recalcLayout(), m.input.Focus()
		}
		return m, nil

	case confirmMCPTool:
		switch k {
		case "y", "Y":
			m.confirm.toolReq.respond(true)
			return m.advanceConfirmQueue()
		case "a", "A":
			m.bridge.AllowForSession(m.confirm.toolReq.server, m.confirm.toolReq.remoteTool)
			m.confirm.toolReq.respond(true)
			return m.advanceConfirmQueue()
		case "n", "N", "esc":
			m.confirm.toolReq.respond(false)
			return m.advanceConfirmQueue()
		}
		return m, nil
	}

	return m, nil
}

func (m Model) advanceConfirmQueue() (Model, tea.Cmd) {
	for len(m.confirmQueue) > 0 {
		next := m.confirmQueue[0]
		m.confirmQueue = m.confirmQueue[1:]
		if !m.responding || next.ctx.Err() != nil {
			next.respond(false)
			continue
		}
		m.confirm = newToolConfirm(&next)
		m.mode = TUIModeConfirm
		return m.recalcLayout(), nil
	}
	m.confirm = nil
	m.mode = TUIModeChat
	return m.recalcLayout(), m.input.Focus()
}

func (m Model) clearToolConfirm() Model {
	if m.confirm != nil && m.confirm.kind == confirmMCPTool {
		m.confirm.toolReq.respond(false)
		m.confirm = nil
		if m.mode == TUIModeConfirm {
			m.mode = TUIModeChat
		}
	}
	for _, req := range m.confirmQueue {
		req.respond(false)
	}
	m.confirmQueue = nil
	return m.recalcLayout()
}

func (m Model) newAgent(session *memory.Session) *core.AgentLoop {
	loop := core.NewAgentLoop(m.selectedModel, m.config.System, session, m.config.Sandbox)
	return loop.WithMCP(m.mcp)
}

func (m Model) handleAgentEvent(ev core.AgentEvent) (Model, tea.Cmd) {
	switch e := ev.(type) {
	case core.AgentEventInvoke:
		m.agentCh = e.Ch
		if m.agent != nil {
			m.tokenCount = m.agent.TokenCount()
		}
		return m, listenForAgent(m.runID, m.agentCh)

	case core.AgentEventStatus:
		m.statusMsg = sanitizeUI(e.Message, false)
		m.needTokenSync = true
		if m.mcp != nil && strings.HasPrefix(e.Message, "mcp server ") {
			m.mcpSummary = summarizeMCPStatuses(m.mcp.Statuses())
		}
		return m, listenForAgent(m.runID, m.agentCh)

	case core.AgentEventResponseChunk:
		m.syncTokenCount()
		m.statusMsg = ""
		m.tokenCount += e.TokenCount
		var cmd tea.Cmd
		m.chat, cmd = m.chat.Update(chat.ChatEventAgentChunk{
			Type:  message.MessageAgentResponse,
			Chunk: e.Chunk,
		})
		return m, tea.Batch(cmd, listenForAgent(m.runID, m.agentCh))

	case core.AgentEventReasoningChunk:
		m.syncTokenCount()
		m.statusMsg = ""
		m.tokenCount += e.TokenCount
		var cmd tea.Cmd
		m.chat, cmd = m.chat.Update(chat.ChatEventAgentChunk{
			Type:  message.MessageAgentReasoning,
			Chunk: e.Chunk,
		})
		return m, tea.Batch(cmd, listenForAgent(m.runID, m.agentCh))

	case core.AgentEventToolCallStart:
		m.syncTokenCount()
		m.statusMsg = ""
		var cmd tea.Cmd
		m.chat, cmd = m.chat.Update(chat.ChatEventToolCallStart{
			ID:   e.Call.ID,
			Name: e.Call.Name,
		})
		return m, tea.Batch(cmd, listenForAgent(m.runID, m.agentCh))

	case core.AgentEventToolCallDelta:
		m.tokenCount += e.TokenCount
		var cmd tea.Cmd
		m.chat, cmd = m.chat.Update(chat.ChatEventToolCallDelta{
			ID:    e.Call.ID,
			Name:  e.Call.Name,
			Delta: e.Delta,
		})
		return m, tea.Batch(cmd, listenForAgent(m.runID, m.agentCh))

	case core.AgentEventToolResult:
		m.tokenCount += e.TokenCount
		m.needTokenSync = true
		if strings.HasPrefix(m.statusMsg, "subagent") {
			m.statusMsg = ""
		}
		var cmd tea.Cmd
		m.chat, cmd = m.chat.Update(chat.ChatEventToolCallResult{
			ID:      e.Call.ID,
			Name:    e.Call.Name,
			Content: e.Result.Content,
			MainArg: e.Result.MainArg,
			Error:   e.Result.Error,
		})
		return m, tea.Batch(cmd, listenForAgent(m.runID, m.agentCh))

	case core.AgentEventDone:
		m = m.clearToolConfirm()
		m.responding = false
		m.agentCh = nil
		m.needTokenSync = false
		if strings.HasPrefix(m.statusMsg, "Compacting") ||
			strings.HasPrefix(m.statusMsg, "Context limit") ||
			strings.HasPrefix(m.statusMsg, "Malformed") ||
			strings.HasPrefix(m.statusMsg, "Connecting MCP") ||
			strings.HasPrefix(m.statusMsg, "subagent") {
			m.statusMsg = ""
		}
		if m.cancel != nil {
			m.cancel()
			m.cancel = nil
		}
		m.tokenCount = e.TokenCount
		var cmd tea.Cmd
		m.chat, cmd = m.chat.Update(chat.ChatEventAgentDone{})
		return m, cmd

	case core.AgentEventError:
		m = m.clearToolConfirm()
		m.responding = false
		m.agentCh = nil
		m.needTokenSync = false
		m.statusMsg = ""
		if m.cancel != nil {
			m.cancel()
			m.cancel = nil
		}
		if m.agent != nil {
			m.tokenCount = m.agent.TokenCount()
		}
		var cmd tea.Cmd
		m.chat, cmd = m.chat.Update(chat.ChatEventAgentError{Error: e.Error})
		return m, cmd

	default:
		if m.responding {
			return m, listenForAgent(m.runID, m.agentCh)
		}
		return m, nil
	}
}

func (m Model) loadSessionIntoChat(session *memory.Session, cmds []tea.Cmd) (chat.Model, []tea.Cmd) {
	var cmd tea.Cmd
	m.chat, cmd = m.chat.Update(chat.ChatEventLoadSession{
		History: message.FromMessages(session.History()),
	})
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	return m.chat, cmds
}

func (m Model) cancelRun() Model {
	m.runID++
	m.responding = false
	m.agentCh = nil
	m.statusMsg = ""
	m.needTokenSync = false
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
	m = m.clearToolConfirm()
	return m
}

func (m Model) shutdown() Model {
	m = m.cancelRun()
	if m.bridge != nil {
		m.bridge.Close()
	}
	if m.agent != nil {
		_ = m.agent.Close()
		m.agent = nil
	}
	if m.mcp != nil {
		_ = m.mcp.Close()
		m.mcp = nil
	}
	if m.sessions != nil {
		_ = m.sessions.Close()
	}
	return m
}

func (m Model) reportError(err error) (Model, tea.Cmd) {
	m = m.cancelRun()
	var cmd tea.Cmd
	m.chat, cmd = m.chat.Update(chat.ChatEventAgentError{Error: err})
	return m, cmd
}

func (m *Model) syncTokenCount() {
	if m.needTokenSync && m.agent != nil {
		m.tokenCount = m.agent.TokenCount()
		m.needTokenSync = false
	}
}
