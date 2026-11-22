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

	case tea.KeyMsg:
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
					m.agent = core.NewAgentLoop(m.selectedModel, m.config.System, newSession, m.config.Sandbox)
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
			}
		}

	case agentClosedMsg:
		if msg.runID != m.runID {
			return m, nil
		}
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
		m.agent = core.NewAgentLoop(m.selectedModel, m.config.System, session)
		m.tokenCount = m.agent.TokenCount()
		m.mode = TUIModeChat
		cmds = append(cmds, m.input.Focus())
		return m, tea.Batch(cmds...)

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
	}

	if m.responding {
		m.spinner, cmd = m.spinner.Update(msg)
		cmds = append(cmds, cmd)
	}

	return m, tea.Batch(cmds...)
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
		m.statusMsg = e.Message
		m.needTokenSync = true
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
		m.responding = false
		m.agentCh = nil
		m.needTokenSync = false
		if strings.HasPrefix(m.statusMsg, "Compacting") ||
			strings.HasPrefix(m.statusMsg, "Context limit") ||
			strings.HasPrefix(m.statusMsg, "Malformed") {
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
	return m
}

func (m Model) shutdown() Model {
	m = m.cancelRun()
	if m.agent != nil {
		_ = m.agent.Close()
		m.agent = nil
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
