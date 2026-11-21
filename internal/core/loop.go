package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/pragmaticcs/cawder/internal/core/client"
	"github.com/pragmaticcs/cawder/internal/core/common"
	"github.com/pragmaticcs/cawder/internal/core/config"
	"github.com/pragmaticcs/cawder/internal/core/memory"
	"github.com/pragmaticcs/cawder/internal/core/parser"
	"github.com/pragmaticcs/cawder/internal/core/tools"
)

type AgentLoop struct {
	client  *client.OpenAIClient
	parser  *parser.Parser
	tools   *tools.Registry
	memory  *memory.ContextManager
	sandbox *tools.Sandbox
	model   config.AgentModel
	turnSeq int
	initErr error
}

func NewAgentLoop(model config.AgentModel, system string, session *memory.Session) *AgentLoop {
	loop, err := NewAgentLoopInDir(model, system, session, ".")
	if err != nil {
		return &AgentLoop{
			model:   model,
			initErr: err,
		}
	}
	return loop
}

func NewAgentLoopInDir(model config.AgentModel, system string, session *memory.Session, workDir string) (*AgentLoop, error) {
	sb, err := tools.NewSandbox(workDir)
	if err != nil {
		return nil, err
	}

	if dir := sb.Dir(); dir != "" {
		if strings.Contains(system, "{{CWD}}") {
			system = strings.ReplaceAll(system, "{{CWD}}", dir)
		} else {
			system = strings.TrimSpace(system) + fmt.Sprintf(
				"\nCurrent working directory: %s\nAlways use relative paths (e.g. \"file.txt\") for files inside the working directory.",
				dir,
			)
		}
	}

	registry := tools.NewRegistry()
	registry.Register(tools.NewListDirTool(sb))
	registry.Register(tools.NewReadFileTool(sb))
	registry.Register(tools.NewWriteFileTool(sb))
	registry.Register(tools.NewEditFileTool(sb))
	registry.Register(tools.NewExecCommandTool(sb))
	registry.Register(tools.NewSearchTool(sb))

	mem := memory.NewContextManager(
		system,
		model.Context,
		session,
		registry,
	)
	return &AgentLoop{
		client:  client.NewOpenAIClient(model.Url, model.Key),
		parser:  parser.NewParser(parser.DefaultConventions...),
		tools:   registry,
		memory:  mem,
		sandbox: sb,
		model:   model,
	}, nil
}

func (a *AgentLoop) Close() error {
	return a.sandbox.Close()
}

func (a *AgentLoop) TokenCount() int {
	if a.memory == nil {
		return 0
	}
	return a.memory.GetTokenCount()
}

func (a *AgentLoop) SetModel(model config.AgentModel) {
	a.model = model
	a.client = client.NewOpenAIClient(model.Url, model.Key)
	if a.memory != nil {
		a.memory.MaxTokens = int64(model.Context)
	}
}

type agentTurn struct {
	turnSeq      int
	content      strings.Builder
	reasoning    strings.Builder
	toolCalls    []parser.ToolCall
	uiCallIDs    map[string]string
	err          string
	finishReason string
}

func toolCallKey(tc parser.ToolCall) string {
	return fmt.Sprintf("%s:%d", tc.Source, tc.Index)
}

func (t *agentTurn) uiCallID(tc parser.ToolCall) string {
	if id, ok := t.uiCallIDs[toolCallKey(tc)]; ok && id != "" {
		return id
	}
	return tc.ID
}

func (t *agentTurn) ensureToolCallID(tc *parser.ToolCall, lockUI bool) {
	if t.uiCallIDs == nil {
		t.uiCallIDs = make(map[string]string)
	}
	key := toolCallKey(*tc)
	uiID, hasUI := t.uiCallIDs[key]

	if tc.ID == "" {
		if hasUI {
			tc.ID = uiID
			return
		}
		tc.ID = fmt.Sprintf("tool_call_%s_%d_%d", tc.Convention, t.turnSeq, tc.Index)
		t.uiCallIDs[key] = tc.ID
		return
	}

	if !hasUI {
		t.uiCallIDs[key] = tc.ID
		return
	}
	if lockUI {
		tc.ID = uiID
	}
}

func (t *agentTurn) absorb(ev parser.Event) parser.Event {
	switch ev.Type {
	case parser.ParserEventText:
		t.content.WriteString(ev.Text)
	case parser.ParserEventReasoning:
		t.reasoning.WriteString(ev.Text)
	case parser.ParserEventToolCallStart, parser.ParserEventToolCallDelta:
		t.ensureToolCallID(&ev.ToolCall, true)
	case parser.ParserEventToolCall:
		t.ensureToolCallID(&ev.ToolCall, false)
		t.toolCalls = append(t.toolCalls, ev.ToolCall)
	case parser.ParserEventToolCallError:
		t.content.WriteString(ev.Text)
		t.err = ev.Err
	case parser.ParserEventDone:
		t.finishReason = ev.FinishReason
	}
	return ev
}

func (a *AgentLoop) Run(ctx context.Context, prompt string) (<-chan AgentEvent, error) {
	if a.initErr != nil {
		return nil, a.initErr
	}
	if err := a.memory.AddUserMessage(prompt); err != nil {
		return nil, err
	}

	out := make(chan AgentEvent)
	go func() {
		defer close(out)

		for {
			turn, err := a.runOnce(ctx, out)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				common.TrySend[AgentEvent](ctx, out, AgentEventError{Error: err})
				return
			}
			if len(turn.toolCalls) == 0 {
				common.TrySend[AgentEvent](ctx, out, AgentEventDone{
					TokenCount: a.memory.GetTokenCount(),
				})
				return
			}
			if !a.executeToolCalls(ctx, turn, out) {
				return
			}
		}
	}()
	return out, nil
}

func toClientSamplingParams(p *config.AgentModelSamplingParams) client.SamplingParams {
	if p == nil {
		return client.SamplingParams{}
	}
	return client.SamplingParams{
		Temperature:       p.Temperature,
		TopP:              p.TopP,
		TopK:              p.TopK,
		MinP:              p.MinP,
		RepetitionPenalty: p.RepetitionPenalty,
		PresencePenalty:   p.PresencePenalty,
		FrequencyPenalty:  p.FrequencyPenalty,
		Extra:             p.Extra,
	}
}

func (a *AgentLoop) runOnce(ctx context.Context, out chan<- AgentEvent) (agentTurn, error) {
	a.parser.Reset()
	a.turnSeq++

	messages, err := a.memory.Context()
	if err != nil {
		return agentTurn{}, err
	}

	responseCh := a.client.Invoke(
		ctx,
		a.model.Name,
		messages,
		a.tools.ToOpenAI(),
		toClientSamplingParams(a.model.Params),
	)

	turn := agentTurn{turnSeq: a.turnSeq}
	emit := func(ev parser.Event) bool {
		ev = turn.absorb(ev)
		if ev.Type == parser.ParserEventDone {
			return true
		}
		if aev := a.toAgentEvent(ev); aev != nil {
			return common.TrySend(ctx, out, aev)
		}
		return true
	}

	persistPartialOnError := func() {
		if turn.content.Len() > 0 {
			_ = a.memory.AddAgentMessage(turn.content.String(), nil)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return agentTurn{}, ctx.Err()
		case response, ok := <-responseCh:
			if !ok {
				for _, ev := range a.parser.Finalize() {
					if !emit(ev) {
						return agentTurn{}, ctx.Err()
					}
				}
				if turn.finishReason == "length" && len(turn.toolCalls) > 0 {
					persistPartialOnError()
					return agentTurn{}, fmt.Errorf("model response truncated (finish_reason: length); tool call arguments are incomplete")
				}
				if turn.finishReason == "length" && turn.content.Len() == 0 && len(turn.toolCalls) == 0 {
					return agentTurn{}, fmt.Errorf("model response truncated (finish_reason: length) before producing output")
				}
				if turn.err != "" {
					persistPartialOnError()
					return agentTurn{}, fmt.Errorf("tool call error: %s", turn.err)
				}
				if err := a.memory.AddAgentMessage(turn.content.String(), toMemoryToolCalls(turn.toolCalls)); err != nil {
					return agentTurn{}, err
				}
				return turn, nil
			}
			if response.Usage != nil {
				a.memory.UpdateUsage(*response.Usage)
			}
			if response.Error != nil {
				persistPartialOnError()
				return agentTurn{}, response.Error
			}
			for _, ev := range a.parser.Feed(response.Content) {
				if !emit(ev) {
					return agentTurn{}, ctx.Err()
				}
			}
		}
	}
}

func (a *AgentLoop) executeToolCalls(ctx context.Context, turn agentTurn, out chan<- AgentEvent) bool {
	for _, tc := range turn.toolCalls {
		select {
		case <-ctx.Done():
			return false
		default:
		}

		result, err := a.callTool(ctx, tc)
		if err != nil {
			result = tools.ToolCallResult{
				Content: err.Error(),
				Error:   true,
			}
		}

		uiCall := tc
		uiCall.ID = turn.uiCallID(tc)

		if !common.TrySend(ctx, out, AgentEvent(AgentEventToolResult{
			Call:       uiCall,
			Result:     result,
			TokenCount: a.memory.EstimateString(result.Content),
		})) {
			return false
		}
		if err := a.memory.AddToolMessage(tc.ID, result.Content); err != nil {
			common.TrySend(ctx, out, AgentEvent(AgentEventError{Error: err}))
			return false
		}
	}
	return true
}

func (a *AgentLoop) callTool(ctx context.Context, tc parser.ToolCall) (tools.ToolCallResult, error) {
	t, ok := a.tools.Get(tc.Name)
	if !ok {
		return tools.ToolCallResult{}, fmt.Errorf("unknown tool %q", tc.Name)
	}

	rawArgs := strings.TrimSpace(tc.Arguments)
	if rawArgs == "" {
		rawArgs = "{}"
	} else if !json.Valid([]byte(rawArgs)) {
		if repaired := parser.RepairJSONControlChars(rawArgs); json.Valid([]byte(repaired)) {
			rawArgs = repaired
		}
	}
	rawArgs = coerceArgsForSchema(rawArgs, t.Schema())

	return t.Call(ctx, json.RawMessage(rawArgs))
}

func coerceArgsForSchema(rawArgs string, schema map[string]any) string {
	if schema == nil {
		return rawArgs
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return rawArgs
	}

	dec := json.NewDecoder(strings.NewReader(rawArgs))
	dec.UseNumber()
	var argsMap map[string]any
	if err := dec.Decode(&argsMap); err != nil || argsMap == nil {
		return rawArgs
	}

	changed := false
	for k, v := range argsMap {
		propSchema, ok := props[k].(map[string]any)
		if !ok {
			continue
		}
		typ, _ := propSchema["type"].(string)
		s, isStr := v.(string)
		if !isStr {
			continue
		}
		switch typ {
		case "integer":
			if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
				argsMap[k] = n
				changed = true
			}
		case "number":
			if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				argsMap[k] = f
				changed = true
			}
		case "boolean":
			if b, err := strconv.ParseBool(strings.TrimSpace(s)); err == nil {
				argsMap[k] = b
				changed = true
			}
		case "object", "array":
			subDec := json.NewDecoder(strings.NewReader(s))
			subDec.UseNumber()
			var sub any
			if subDec.Decode(&sub) == nil {
				argsMap[k] = sub
				changed = true
			}
		}
	}
	if !changed {
		return rawArgs
	}
	b, err := json.Marshal(argsMap)
	if err != nil {
		return rawArgs
	}
	return string(b)
}

func toMemoryToolCalls(calls []parser.ToolCall) []memory.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]memory.ToolCall, 0, len(calls))
	for _, c := range calls {
		out = append(out, memory.ToolCall{
			ID:        c.ID,
			Name:      c.Name,
			Arguments: c.Arguments,
		})
	}
	return out
}

func (a *AgentLoop) toAgentEvent(ev parser.Event) AgentEvent {
	switch ev.Type {
	case parser.ParserEventText:
		return AgentEventResponseChunk{
			Chunk:      ev.Text,
			TokenCount: a.memory.EstimateString(ev.Text),
		}
	case parser.ParserEventReasoning:
		return AgentEventReasoningChunk{
			Chunk:      ev.Text,
			TokenCount: a.memory.EstimateString(ev.Text),
		}
	case parser.ParserEventToolCallStart:
		return AgentEventToolCallStart{Call: ev.ToolCall}
	case parser.ParserEventToolCallDelta:
		return AgentEventToolCallDelta{
			Call:       ev.ToolCall,
			Delta:      ev.ToolCall.Arguments,
			TokenCount: a.memory.EstimateString(ev.ToolCall.Arguments),
		}
	case parser.ParserEventToolCallError:
		if ev.Text != "" {
			return AgentEventResponseChunk{
				Chunk:      ev.Text,
				TokenCount: a.memory.EstimateString(ev.Text),
			}
		}
		return nil
	default:
		return nil
	}
}