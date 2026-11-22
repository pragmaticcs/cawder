package message

import (
	"strings"

	"github.com/pragmaticcs/cawder/internal/core/memory"
)

type MessageType int

const (
	MessageUserResponse MessageType = iota
	MessageAgentResponse
	MessageAgentReasoning
	MessageToolCall
	MessageError
)

type ToolStatus int

const (
	ToolStatusRunning ToolStatus = iota
	ToolStatusDone
	ToolStatusError
)

type Model struct {
	Type    MessageType
	Content string   // Type == MessageUserResponse, MessageAgentResponse, MessageAgentReasoning, or MessageError
	Tool    ToolInfo // Type == MessageToolCall

	rendered      string
	renderedWidth int
}

func New(msgType MessageType, content string) Model {
	return Model{
		Type:    msgType,
		Content: content,
	}
}

func (m *Model) StreamToken(token string) {
	m.Content += token
	m.rendered = ""
}

func FromMessages(msgs []memory.Message) []Model {
	models := make([]Model, 0, len(msgs))
	pending := make(map[string]int)

	for _, m := range msgs {
		if m.Compaction {
			continue
		}
		switch m.Role {
		case memory.RoleUser:
			models = append(models, New(MessageUserResponse, m.Content))

		case memory.RoleAssistant:
			if strings.TrimSpace(m.Content) != "" {
				models = append(models, New(MessageAgentResponse, m.Content))
			}
			for _, tc := range m.ToolCalls {
				tm := NewToolCall(tc.ID, tc.Name)
				tm.Tool.MainArg = extractMainArgPreview(tc.Arguments)
				pending[tc.ID] = len(models)
				models = append(models, tm)
			}

		case memory.RoleTool:
			isErr := strings.HasPrefix(m.Content, "error:")
			if idx, ok := pending[m.ToolCallID]; ok {
				models[idx].CompleteToolCall("", "", m.Content, isErr)
				delete(pending, m.ToolCallID)
			} else {
				tm := NewToolCall(m.ToolCallID, "")
				tm.CompleteToolCall("", "", m.Content, isErr)
				models = append(models, tm)
			}

		case memory.RoleSystem, memory.RoleDeveloper:
			// Skip

		default:
			models = append(models, New(MessageError, "unknown role: "+string(m.Role)))
		}
	}
	for _, idx := range pending {
		models[idx].CompleteToolCall("", "", "error: tool call interrupted before completion", true)
	}

	return models
}

func FromMessage(m memory.Message) []Model {
	switch m.Role {
	case memory.RoleUser:
		return []Model{New(MessageUserResponse, m.Content)}

	case memory.RoleAssistant:
		var models []Model
		if strings.TrimSpace(m.Content) != "" {
			models = append(models, New(MessageAgentResponse, m.Content))
		}
		for _, tc := range m.ToolCalls {
			tm := NewToolCall(tc.ID, tc.Name)
			tm.Tool.MainArg = extractMainArgPreview(tc.Arguments)
			models = append(models, tm)
		}
		return models

	case memory.RoleSystem, memory.RoleDeveloper, memory.RoleTool:
		return nil

	default:
		return []Model{New(MessageError, "unknown role: "+string(m.Role))}
	}
}
