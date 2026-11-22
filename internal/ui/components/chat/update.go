package chat

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/pragmaticcs/cawder/internal/ui/components/message"
)

type ChatEventUserMessage struct {
	Content string
}
type ChatEventAgentChunk struct {
	Type  message.MessageType
	Chunk string
}
type ChatEventAgentDone struct{}
type ChatEventSize struct {
	Width, Height int
}
type ChatEventAgentError struct {
	Error error
}
type ChatEventToolCallStart struct {
	ID   string
	Name string
}
type ChatEventToolCallDelta struct {
	ID    string
	Name  string
	Delta string
}
type ChatEventToolCallResult struct {
	ID      string
	Name    string
	Content string
	MainArg string
	Error   bool
}
type ChatEventLoadSession struct {
	History []message.Model
}

func (m Model) Update(msg tea.Msg) (Model, tea.Cmd) {
	switch msg := msg.(type) {
	case ChatEventSize:
		m.SetSize(msg.Width, msg.Height)
		return m, nil

	case ChatEventUserMessage:
		m.flushStreaming()
		m.messages = append(m.messages, message.New(message.MessageUserResponse, msg.Content))
		m.sync(true)
		return m, nil

	case ChatEventAgentError:
		m.flushStreaming()
		m.finishRunningTools("error: " + msg.Error.Error())
		m.messages = append(m.messages, message.New(message.MessageError, msg.Error.Error()))
		m.sync(false)
		return m, nil

	case ChatEventAgentChunk:
		if m.streaming != nil {
			if m.streaming.Type != msg.Type {
				m.flushStreaming()
				newMsg := message.New(msg.Type, msg.Chunk)
				m.streaming = &newMsg
			} else {
				m.streaming.StreamToken(msg.Chunk)
			}
		} else {
			newMsg := message.New(msg.Type, msg.Chunk)
			m.streaming = &newMsg
		}
		m.sync(false)
		return m, nil

	case ChatEventToolCallStart:
		m.flushStreaming()
		tc := message.NewToolCall(msg.ID, msg.Name)
		m.toolIndex[msg.ID] = len(m.messages)
		m.messages = append(m.messages, tc)
		m.sync(false)
		return m, nil

	case ChatEventToolCallDelta:
		idx, ok := m.toolIndex[msg.ID]
		if !ok || idx >= len(m.messages) {
			m.flushStreaming()
			tc := message.NewToolCall(msg.ID, msg.Name)
			idx = len(m.messages)
			m.toolIndex[msg.ID] = idx
			m.messages = append(m.messages, tc)
		}
		m.messages[idx].AppendToolDelta(msg.Name, msg.Delta)
		m.sync(false)
		return m, nil

	case ChatEventToolCallResult:
		idx, ok := m.toolIndex[msg.ID]
		if !ok || idx >= len(m.messages) {
			m.flushStreaming()
			tc := message.NewToolCall(msg.ID, msg.Name)
			idx = len(m.messages)
			m.toolIndex[msg.ID] = idx
			m.messages = append(m.messages, tc)
		}
		m.messages[idx].CompleteToolCall(msg.Name, msg.MainArg, msg.Content, msg.Error)
		m.sync(false)
		return m, nil

	case ChatEventAgentDone:
		m.flushStreaming()
		m.finishRunningTools("cancelled")
		m.sync(false)
		return m, nil

	case ChatEventLoadSession:
		m.streaming = nil
		m.toolIndex = make(map[string]int)
		m.messages = msg.History
		m.sync(true)
		return m, nil
	}

	var cmd tea.Cmd
	m.viewport, cmd = m.viewport.Update(msg)
	return m, cmd
}

func (m *Model) flushStreaming() {
	if m.streaming == nil {
		return
	}
	m.messages = append(m.messages, *m.streaming)
	m.streaming = nil
}

func (m *Model) finishRunningTools(reason string) {
	for i := range m.messages {
		if m.messages[i].Type == message.MessageToolCall &&
			m.messages[i].Tool.Status == message.ToolStatusRunning {
			m.messages[i].CompleteToolCall("", "", reason, true)
		}
	}
}

func (m *Model) sync(forceBottom bool) {
	if !m.ready {
		return
	}
	wasAtBottom := forceBottom || m.viewport.AtBottom()

	var b strings.Builder
	for i := range m.messages {
		if i != 0 {
			b.WriteByte('\n')
		}
		b.WriteString(m.messages[i].View(m.renderers, m.width))
	}
	if m.streaming != nil {
		if len(m.messages) > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(m.streaming.View(m.renderers, m.width))
	}

	m.viewport.SetContent(b.String())
	if wasAtBottom {
		m.viewport.GotoBottom()
	}
}
