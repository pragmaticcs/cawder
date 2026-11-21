package memory

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/openai/openai-go"
	"github.com/pragmaticcs/cawder/internal/core/tools"
)

const ReservedBuffer int64 = 8096

type Turn struct {
	Messages []Message
}

func NewTurn(messages ...Message) Turn {
	turn := Turn{}
	for _, msg := range messages {
		turn.Append(msg)
	}
	return turn
}

func (t *Turn) Append(msg Message) {
	t.Messages = append(t.Messages, msg)
}

type ContextManager struct {
	History []Turn
	System  Message
	Session *Session
	tools   *tools.Registry

	MaxTokens           int64
	lastPromptCharCount int64
	reservedTokenCount  int64
	estimator           *TokenEstimator
}

func NewContextManager(system string, maxTokens int, session *Session, tools *tools.Registry) *ContextManager {
	var msgs []Message
	if session != nil {
		msgs = session.history
	}
	return &ContextManager{
		History:            loadTurns(msgs),
		System:             Message{Role: RoleSystem, Content: system},
		Session:            session,
		tools:              tools,
		MaxTokens:          int64(maxTokens),
		estimator:          NewTokenEstimator(),
		reservedTokenCount: ReservedBuffer,
	}
}

func loadTurns(messages []Message) []Turn {
	var turns []Turn
	var currTurn Turn
	started := false
	for _, msg := range messages {
		if msg.Role == RoleUser {
			if started {
				turns = append(turns, currTurn)
			}
			currTurn, started = NewTurn(), true
		} else if !started {
			currTurn, started = NewTurn(), true
		}
		currTurn.Append(msg)
	}
	if started {
		turns = append(turns, currTurn)
	}
	return turns
}

func (m *ContextManager) add(msg Message) error {
	if msg.Role == RoleUser || len(m.History) == 0 {
		m.History = append(m.History, NewTurn(msg))
	} else {
		m.History[len(m.History)-1].Append(msg)
	}
	if m.Session != nil {
		if err := m.Session.Append(msg); err != nil {
			return fmt.Errorf("persist message: %w", err)
		}
	}
	return nil
}

func (m *ContextManager) AddUserMessage(content string) error {
	return m.add(Message{
		Role:    RoleUser,
		Content: content,
	})
}

func (m *ContextManager) AddAgentMessage(content string, toolCalls []ToolCall) error {
	return m.add(Message{
		Role:      RoleAssistant,
		Content:   content,
		ToolCalls: toolCalls,
	})
}

func (m *ContextManager) AddToolMessage(toolCallID, content string) error {
	return m.add(Message{
		Role:       RoleTool,
		Content:    content,
		ToolCallID: toolCallID,
	})
}

func (m *ContextManager) UpdateUsage(usage openai.CompletionUsage) {
	if usage.PromptTokens > 0 && m.lastPromptCharCount > 0 {
		m.estimator.Update(int(m.lastPromptCharCount), int(usage.PromptTokens))
	}
}

func (m *ContextManager) toolSchemaCharCount() int {
	if m.tools == nil {
		return 0
	}
	defs := m.tools.ToOpenAI()
	if len(defs) == 0 {
		return 0
	}
	b, err := json.Marshal(defs)
	if err != nil {
		return 0
	}
	return len(b)
}

func (m *ContextManager) Context() ([]openai.ChatCompletionMessageParamUnion, error) {
	ctx, err := m.assembleContext()
	if err != nil {
		return nil, err
	}

	charCount := m.toolSchemaCharCount()
	out := make([]openai.ChatCompletionMessageParamUnion, 0, len(ctx))
	for _, msg := range ctx {
		charCount += msg.CharCount()
		p, err := msg.ToOpenAI()
		if err != nil {
			return nil, fmt.Errorf("convert message (role=%s): %w", msg.Role, err)
		}
		out = append(out, p)
	}

	m.lastPromptCharCount = int64(charCount)
	return out, nil
}

func (m *ContextManager) assembleContext() ([]Message, error) {
	var ids []int
	used := m.estimator.EstimateMessage(m.System) + m.estimator.Estimate(m.toolSchemaCharCount())
	msgCount := 1
	reserved := min(m.reservedTokenCount, max(m.MaxTokens/4, 0))
	budget := m.MaxTokens - reserved

	for i, turn := range slices.Backward(m.History) {
		tokenCount := m.estimator.EstimateTurn(turn)
		if used+tokenCount > int(budget) {
			break
		}
		ids = append(ids, i)
		msgCount += len(turn.Messages)
		used += tokenCount
	}

	if len(ids) == 0 && len(m.History) > 0 {
		lastIdx := len(m.History) - 1
		lastTurn := m.History[lastIdx]
		if used+m.estimator.EstimateTurn(lastTurn) <= int(m.MaxTokens) {
			ids = append(ids, lastIdx)
			msgCount += len(lastTurn.Messages)
		}
	}

	if len(ids) == 0 {
		return nil, fmt.Errorf("context too small for prompt")
	}

	ctx := make([]Message, 0, msgCount)
	ctx = append(ctx, m.System)
	for _, id := range slices.Backward(ids) {
		turn := m.History[id]
		ctx = append(ctx, turn.Messages...)
	}
	return sanitizeToolMessages(ctx), nil
}

func sanitizeToolMessages(msgs []Message) []Message {
	out := make([]Message, 0, len(msgs))
	var pending []string
	answered := make(map[string]bool)

	flushPending := func() {
		for _, id := range pending {
			if !answered[id] {
				out = append(out, Message{
					Role:       RoleTool,
					ToolCallID: id,
					Content:    "error: tool call interrupted before completion",
				})
			}
		}
		pending = pending[:0]
		clear(answered)
	}

	for _, msg := range msgs {
		if msg.Role == RoleTool {
			if len(pending) == 0 {
				continue
			}
			answered[msg.ToolCallID] = true
			out = append(out, msg)
			continue
		}

		flushPending()
		out = append(out, msg)
		if msg.Role == RoleAssistant && len(msg.ToolCalls) > 0 {
			for _, tc := range msg.ToolCalls {
				if tc.ID != "" {
					pending = append(pending, tc.ID)
				}
			}
		}
	}
	flushPending()
	return out
}

func (m *ContextManager) GetTokenCount() int {
	total := m.estimator.EstimateMessage(m.System) + m.estimator.Estimate(m.toolSchemaCharCount())
	for _, turn := range m.History {
		total += m.estimator.EstimateTurn(turn)
	}
	return total
}

func (m *ContextManager) EstimateTokens(chars int) int {
	return m.estimator.Estimate(chars)
}

func (m *ContextManager) EstimateString(s string) int {
	return m.estimator.EstimateString(s)
}

func (m *ContextManager) LastPromptTokenEstimate() int {
	return m.estimator.Estimate(int(m.lastPromptCharCount))
}