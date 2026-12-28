package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/openai/openai-go"
	"github.com/pragmaticcs/cawder/internal/core/client"
	"github.com/pragmaticcs/cawder/internal/core/common"
	"github.com/pragmaticcs/cawder/internal/core/config"
	mcpclient "github.com/pragmaticcs/cawder/internal/core/mcp"
	"github.com/pragmaticcs/cawder/internal/core/memory"
	"github.com/pragmaticcs/cawder/internal/core/parser"
	"github.com/pragmaticcs/cawder/internal/core/tools"
)

const (
	maxParseRetries           = 4
	maxDuplicateToolCalls     = 4
	maxSubagentDuplicateCalls = 3
	compactionMaxTokens       = 2048
	subagentMaxSteps          = 10
	subagentMaxDuration       = 10 * time.Minute
)

const subagentSystemPrompt = "You are a focused read-only codebase research sub-agent. " +
	"Inspect files efficiently using list_dir, search, and read_file (use offset/limit on large files). " +
	"Return only a concise, factual report answering the task with exact relative file paths, " +
	"symbol names, and line numbers. Report only what you directly observed; do not invent or speculate."

type AgentLoop struct {
	client          *client.OpenAIClient
	parser          *parser.Parser
	tools           *tools.Registry
	memory          *memory.ContextManager
	longTerm        *memory.LongTermStore
	sandbox         *tools.Sandbox
	sbWarnOnce      sync.Once
	mcp             *mcpclient.Manager
	mcpSyncEpoch    uint64
	seenMCPWarnings map[string]bool
	model           config.AgentModel
	turnSeq         int
	ownsSandbox     bool
	isSubagent      bool
	maxSteps        int
	finalText       string
	initErr         error
}

func NewAgentLoop(model config.AgentModel, system string, session *memory.Session, sandbox ...config.SandboxConfig) *AgentLoop {
	loop, err := NewAgentLoopInDir(model, system, session, ".", sandbox...)
	if err != nil {
		return &AgentLoop{
			model:   model,
			initErr: err,
		}
	}
	return loop
}

func NewAgentLoopInDir(model config.AgentModel, system string, session *memory.Session, workDir string, sandbox ...config.SandboxConfig) (*AgentLoop, error) {
	sbCfg := config.DefaultSandboxConfig()
	if len(sandbox) > 0 {
		sbCfg = sandbox[0].WithDefaults()
	}

	sb, err := tools.NewConfiguredSandbox(workDir, sbCfg)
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
		if sb.IsSandboxed() {
			netState := "disabled"
			if sb.NetworkEnabled() {
				netState = "enabled"
			}
			system += fmt.Sprintf("\nCommand sandbox: active (only %s is writable; outbound network is %s).", dir, netState)
		}
	}

	registry := tools.NewRegistry()
	registry.Register(tools.NewListDirTool(sb))
	registry.Register(tools.NewReadFileTool(sb))
	registry.Register(tools.NewWriteFileTool(sb))
	registry.Register(tools.NewEditFileTool(sb))
	registry.Register(tools.NewExecCommandTool(sb))
	registry.Register(tools.NewSearchTool(sb))

	loop := &AgentLoop{
		client:      client.NewOpenAIClient(model.Url, model.Key),
		parser:      parser.NewParser(parser.DefaultConventions...),
		tools:       registry,
		sandbox:     sb,
		model:       model,
		ownsSandbox: true,
	}
	registry.ReplaceGroup("subagent", []tools.Tool{tools.NewSubagentTool(sb, loop.runSubagent)})

	mem := memory.NewContextManager(
		system,
		model.Context,
		session,
		registry,
	)
	loop.memory = mem

	if session != nil {
		if projFile, globalFile, sessDir := session.MemoryPaths(); projFile != "" {
			ltm := memory.NewLongTermStore(projFile, globalFile, sessDir)
			ltm.SetCurrentSessionID(session.ID)
			registry.ReplaceGroup("memory", []tools.Tool{tools.NewMemoryTool(ltm)})
			mem.SetLongTermMemory(ltm)
			loop.longTerm = ltm
		}
	}

	return loop, nil
}

func (a *AgentLoop) WithMCP(m *mcpclient.Manager) *AgentLoop {
	if a == nil || a.initErr != nil {
		return a
	}
	a.mcp = m
	a.mcpSyncEpoch = 0
	if a.mcp != nil && a.tools != nil && a.mcp.Ready() {
		_ = a.mcp.Sync(context.Background(), a.tools, &a.mcpSyncEpoch)
	}
	return a
}

func (a *AgentLoop) WithMemory(ltm *memory.LongTermStore) *AgentLoop {
	if a == nil || a.initErr != nil {
		return a
	}
	a.longTerm = ltm
	if a.tools != nil {
		if ltm != nil {
			a.tools.ReplaceGroup("memory", []tools.Tool{tools.NewMemoryTool(ltm)})
		} else {
			a.tools.ReplaceGroup("memory", nil)
		}
	}
	if a.memory != nil {
		a.memory.SetLongTermMemory(ltm)
	}
	return a
}

func (a *AgentLoop) LongTermMemory() *memory.LongTermStore {
	if a == nil {
		return nil
	}
	return a.longTerm
}

func (a *AgentLoop) RefreshMemory() {
	if a == nil || a.memory == nil {
		return
	}
	a.memory.RefreshLongTermMemory()
}

func (a *AgentLoop) Close() error {
	if a == nil || !a.ownsSandbox || a.sandbox == nil {
		return nil
	}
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
		a.memory.SetMaxTokens(model.Context)
	}
}

type agentTurn struct {
	turnSeq      int
	content      strings.Builder
	reasoning    strings.Builder
	toolCalls    []parser.ToolCall
	uiCallIDs    map[string]string
	openOrder    []string
	openUICalls  map[string]parser.ToolCall
	err          string
	errText      string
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

func (t *agentTurn) trackOpenUI(tc parser.ToolCall) {
	if t.openUICalls == nil {
		t.openUICalls = make(map[string]parser.ToolCall)
	}
	key := toolCallKey(tc)
	if _, exists := t.openUICalls[key]; !exists {
		t.openOrder = append(t.openOrder, key)
	}
	t.openUICalls[key] = tc
}

func (t *agentTurn) closeOpenUI(tc parser.ToolCall) (parser.ToolCall, bool) {
	if t.openUICalls == nil {
		return parser.ToolCall{}, false
	}
	key := toolCallKey(tc)
	openCall, exists := t.openUICalls[key]
	if !exists {
		return parser.ToolCall{}, false
	}
	delete(t.openUICalls, key)
	return openCall, true
}

func (t *agentTurn) absorb(ev parser.Event) parser.Event {
	switch ev.Type {
	case parser.ParserEventText:
		t.content.WriteString(ev.Text)
	case parser.ParserEventReasoning:
		t.reasoning.WriteString(ev.Text)
	case parser.ParserEventToolCallStart:
		t.ensureToolCallID(&ev.ToolCall, true)
		t.trackOpenUI(ev.ToolCall)
	case parser.ParserEventToolCallDelta:
		t.ensureToolCallID(&ev.ToolCall, true)
		if t.openUICalls != nil {
			if _, ok := t.openUICalls[toolCallKey(ev.ToolCall)]; ok {
				t.openUICalls[toolCallKey(ev.ToolCall)] = ev.ToolCall
			}
		}
	case parser.ParserEventToolCall:
		t.ensureToolCallID(&ev.ToolCall, false)
		t.toolCalls = append(t.toolCalls, ev.ToolCall)
	case parser.ParserEventToolCallError:
		t.ensureToolCallID(&ev.ToolCall, true)
		t.err = ev.Err
		t.errText = ev.Text
	case parser.ParserEventDone:
		t.finishReason = ev.FinishReason
	}
	return ev
}

func (a *AgentLoop) syncMCP(ctx context.Context, out chan<- AgentEvent) bool {
	if a.mcp == nil {
		return true
	}
	if !a.mcp.Ready() {
		if !common.TrySend[AgentEvent](ctx, out, AgentEventStatus{Message: "Connecting MCP servers..."}) {
			return false
		}
		if err := a.mcp.WaitReady(ctx); err != nil {
			return false
		}
	}
	for _, w := range a.mcp.Sync(ctx, a.tools, &a.mcpSyncEpoch) {
		if a.seenMCPWarnings == nil {
			a.seenMCPWarnings = make(map[string]bool)
		}
		if a.seenMCPWarnings[w] {
			continue
		}
		a.seenMCPWarnings[w] = true
		if !common.TrySend[AgentEvent](ctx, out, AgentEventStatus{Message: w}) {
			return false
		}
	}
	return true
}

func (a *AgentLoop) Run(ctx context.Context, prompt string) (<-chan AgentEvent, error) {
	if a.initErr != nil {
		return nil, a.initErr
	}
	a.finalText = ""
	if err := a.memory.AddUserMessage(prompt); err != nil {
		return nil, err
	}

	out := make(chan AgentEvent)
	go func() {
		defer close(out)

		if !a.isSubagent {
			if warn := a.sandbox.Warning(); warn != "" {
				var aborted bool
				a.sbWarnOnce.Do(func() {
					if !common.TrySend[AgentEvent](ctx, out, AgentEventStatus{Message: warn}) {
						aborted = true
					}
				})
				if aborted {
					return
				}
			}
		}

		var prevSig, lastSig string
		repeatCount := 0
		altCount := 0
		step := 0
		forceWrapUp := false

		for {
			step++
			if !a.syncMCP(ctx, out) {
				return
			}
			if !a.isSubagent {
				if _, err := a.maybeCompact(ctx, out); err != nil {
					if ctx.Err() != nil {
						return
					}
					common.TrySend[AgentEvent](ctx, out, AgentEventError{Error: err})
					return
				}
			}

			allowTools := !forceWrapUp && (a.maxSteps <= 0 || step < a.maxSteps)
			if a.isSubagent && !allowTools {
				if !common.TrySend[AgentEvent](ctx, out, AgentEventStatus{Message: "Summarizing findings..."}) {
					return
				}
			}

			turn, err := a.runStepWithRecovery(ctx, out, allowTools)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				common.TrySend[AgentEvent](ctx, out, AgentEventError{Error: err})
				return
			}

			if !allowTools {
				if turn.content.Len() == 0 {
					common.TrySend[AgentEvent](ctx, out, AgentEventError{
						Error: errors.New("subagent reached step limit without producing a summary"),
					})
					return
				}
				a.finalText = turn.content.String()
				common.TrySend[AgentEvent](ctx, out, AgentEventDone{
					TokenCount: a.memory.GetTokenCount(),
				})
				return
			}

			if len(turn.toolCalls) == 0 {
				a.finalText = turn.content.String()
				common.TrySend[AgentEvent](ctx, out, AgentEventDone{
					TokenCount: a.memory.GetTokenCount(),
				})
				return
			}

			sig := toolCallsSignature(turn.toolCalls)
			switch {
			case sig == lastSig:
				repeatCount++
				altCount = 0
			case prevSig != "" && sig == prevSig:
				altCount++
				repeatCount = 1
				prevSig, lastSig = lastSig, sig
			default:
				altCount = 0
				repeatCount = 1
				prevSig, lastSig = lastSig, sig
			}

			dupLimit := maxDuplicateToolCalls
			if a.isSubagent {
				dupLimit = maxSubagentDuplicateCalls
			}
			skipExec := false
			if repeatCount >= dupLimit || altCount >= dupLimit {
				if a.isSubagent {
					forceWrapUp = true
					skipExec = true
				} else {
					reason := fmt.Sprintf("agent stopped after repeating identical tool call %q %d times", turn.toolCalls[0].Name, repeatCount)
					if altCount >= dupLimit {
						reason = fmt.Sprintf("agent stopped after alternating duplicate tool calls ending with %q", turn.toolCalls[0].Name)
					}
					common.TrySend[AgentEvent](ctx, out, AgentEventError{
						Error: errors.New(reason),
					})
					return
				}
			}

			var extraNotes []string
			if turn.err != "" {
				extraNotes = append(extraNotes, fmt.Sprintf("[Warning: an additional tool call in your response failed to parse (%s) and was skipped]", turn.err))
			}
			if a.maxSteps > 0 && step == a.maxSteps-1 {
				forceWrapUp = true
				extraNotes = append(extraNotes, "[Note: Tool budget reached. Do NOT call any more tools; provide your concise final summary now based only on what you observed.]")
			} else if forceWrapUp {
				extraNotes = append(extraNotes, "[Note: Duplicate tool call loop detected. Do NOT call any more tools; summarize what you observed so far or state what could not be found.]")
			} else if repeatCount >= 2 && repeatCount < dupLimit {
				extraNotes = append(extraNotes, "[Warning: you have issued the exact same tool call multiple times in a row. Inspect prior results and choose a different tool, arguments, or approach.]")
			} else if altCount >= 2 && altCount < dupLimit {
				extraNotes = append(extraNotes, "[Warning: you are alternating between the same tool calls without progress. Inspect prior results and try a different approach.]")
			}
			if !a.executeToolCalls(ctx, turn, out, strings.Join(extraNotes, "\n"), skipExec) {
				return
			}
		}
	}()
	return out, nil
}

func (a *AgentLoop) runStepWithRecovery(ctx context.Context, out chan<- AgentEvent, allowTools bool) (agentTurn, error) {
	var transient []openai.ChatCompletionMessageParamUnion
	parseRetries := 0
	overflowRetried := false

	for {
		turn, err := a.runOnce(ctx, out, transient, allowTools)
		if err == nil {
			return turn, nil
		}
		if ctx.Err() != nil {
			return agentTurn{}, ctx.Err()
		}

		if !overflowRetried && isContextOverflowError(err) {
			overflowRetried = true
			common.TrySend[AgentEvent](ctx, out, AgentEventStatus{
				Message: "Context limit hit; shrinking context and retrying...",
			})
			a.memory.TightenEstimator(0.80)
			compacted := false
			if !a.isSubagent {
				compacted, _ = a.maybeCompact(ctx, out)
			}
			if !compacted {
				a.memory.ForceShrink()
			}
			continue
		}

		var parseErr *recoverableParseError
		if allowTools && errors.As(err, &parseErr) && parseRetries < maxParseRetries {
			parseRetries++
			common.TrySend[AgentEvent](ctx, out, AgentEventStatus{
				Message: fmt.Sprintf("Malformed tool call (%d/%d); requesting correction...", parseRetries, maxParseRetries),
			})
			snippet := tailSnippetUTF8(parseErr.rawText, 800)
			transient = []openai.ChatCompletionMessageParamUnion{
				openai.AssistantMessage(snippet),
				openai.UserMessage(fmt.Sprintf(
					"Your previous tool call failed to parse (%s). Re-emit a valid tool call with properly formatted arguments, or respond without a tool call.",
					parseErr.reason,
				)),
			}
			continue
		}

		return agentTurn{}, err
	}
}

func tailSnippetUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := len(s) - maxBytes
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return "..." + s[cut:]
}

type recoverableParseError struct {
	reason  string
	rawText string
}

func (e *recoverableParseError) Error() string {
	return fmt.Sprintf("tool call error: %s", e.reason)
}

func (a *AgentLoop) maybeCompact(ctx context.Context, out chan<- AgentEvent) (bool, error) {
	plan, needed := a.memory.NeedsCompaction()
	if !needed {
		return false, nil
	}

	common.TrySend[AgentEvent](ctx, out, AgentEventStatus{
		Message: "Compacting conversation context...",
	})

	temp := 0.1
	sampling := toClientSamplingParams(a.model.Params)
	sampling.Temperature = &temp

	maxOut := compactionMaxTokens
	if a.model.Context > 0 {
		maxOut = min(compactionMaxTokens, max(512, a.model.Context/8))
	}

	rawSummary, _, err := a.client.Complete(ctx, a.model.Name, plan.Messages, maxOut, sampling)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, nil
	}

	summary := stripReasoningTags(rawSummary)
	if summary == "" {
		return false, nil
	}
	if err := a.memory.ApplyCompaction(plan.CompactEnd, summary); err != nil {
		return false, err
	}
	return true, nil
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
		ReasoningEffort:   p.ReasoningEffort,
		Extra:             p.Extra,
	}
}

func (a *AgentLoop) runOnce(
	ctx context.Context,
	out chan<- AgentEvent,
	transient []openai.ChatCompletionMessageParamUnion,
	allowTools bool,
) (agentTurn, error) {
	a.parser.Reset()
	a.turnSeq++

	messages, err := a.memory.Context()
	if err != nil {
		return agentTurn{}, err
	}
	if len(transient) > 0 {
		messages = append(messages, transient...)
	}

	var openAITools []openai.ChatCompletionToolParam
	if allowTools && a.tools != nil {
		openAITools = a.tools.ToOpenAI()
	}

	responseCh := a.client.Invoke(
		ctx,
		a.model.Name,
		messages,
		openAITools,
		toClientSamplingParams(a.model.Params),
	)

	turn := agentTurn{turnSeq: a.turnSeq}

	closeDanglingUI := func(reason string) bool {
		if len(turn.openUICalls) == 0 {
			return true
		}
		for _, key := range turn.openOrder {
			call, ok := turn.openUICalls[key]
			if !ok {
				continue
			}
			delete(turn.openUICalls, key)
			if !common.TrySend[AgentEvent](ctx, out, AgentEventToolResult{
				Call: call,
				Result: tools.ToolCallResult{
					Content: "error: " + reason,
					Error:   true,
				},
			}) {
				return false
			}
		}
		return true
	}

	emit := func(ev parser.Event) bool {
		if !allowTools {
			switch ev.Type {
			case parser.ParserEventToolCallStart,
				parser.ParserEventToolCallDelta,
				parser.ParserEventToolCall,
				parser.ParserEventToolCallError:
				return true
			}
		}
		ev = turn.absorb(ev)
		switch ev.Type {
		case parser.ParserEventDone:
			return true
		case parser.ParserEventToolCall:
			turn.closeOpenUI(ev.ToolCall)
		case parser.ParserEventToolCallError:
			if openCall, ok := turn.closeOpenUI(ev.ToolCall); ok {
				return common.TrySend[AgentEvent](ctx, out, AgentEventToolResult{
					Call: openCall,
					Result: tools.ToolCallResult{
						Content: "error: " + ev.Err,
						Error:   true,
					},
				})
			}
			return true
		}
		if aev := a.toAgentEvent(ev); aev != nil {
			return common.TrySend(ctx, out, aev)
		}
		return true
	}

	persistCleanTextOnError := func() {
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
				if !allowTools {
					if turn.finishReason == "length" && turn.content.Len() == 0 {
						return agentTurn{}, fmt.Errorf("model response truncated (finish_reason: length) before producing output")
					}
					if turn.content.Len() > 0 {
						if err := a.memory.AddAgentMessage(turn.content.String(), nil); err != nil {
							return agentTurn{}, err
						}
					}
					return turn, nil
				}
				if turn.finishReason == "length" && len(turn.toolCalls) > 0 {
					closeDanglingUI("response truncated at token limit")
					persistCleanTextOnError()
					return agentTurn{}, fmt.Errorf("model response truncated (finish_reason: length); tool call arguments are incomplete")
				}
				if turn.finishReason == "length" && turn.content.Len() == 0 && len(turn.toolCalls) == 0 {
					closeDanglingUI("response truncated at token limit")
					return agentTurn{}, fmt.Errorf("model response truncated (finish_reason: length) before producing output")
				}
				if turn.err != "" && len(turn.toolCalls) == 0 {
					closeDanglingUI(turn.err)
					if turn.finishReason == "length" {
						persistCleanTextOnError()
						return agentTurn{}, fmt.Errorf("tool call truncated (finish_reason: length): %s", turn.err)
					}
					raw := turn.errText
					if raw == "" {
						raw = turn.content.String()
					}
					return agentTurn{}, &recoverableParseError{reason: turn.err, rawText: raw}
				}
				closeDanglingUI("tool call did not complete")
				if turn.finishReason == "length" && turn.content.Len() > 0 {
					common.TrySend[AgentEvent](ctx, out, AgentEventStatus{
						Message: "Model response reached token limit",
					})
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
				closeDanglingUI(response.Error.Error())
				if !isContextOverflowError(response.Error) {
					persistCleanTextOnError()
				}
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

type statusSinkKey struct{}

func withStatusSink(ctx context.Context, out chan<- AgentEvent) context.Context {
	if out == nil {
		return ctx
	}
	return context.WithValue(ctx, statusSinkKey{}, func(msg string) {
		common.TrySend[AgentEvent](ctx, out, AgentEventStatus{Message: msg})
	})
}

func emitStatus(ctx context.Context, msg string) {
	if fn, ok := ctx.Value(statusSinkKey{}).(func(string)); ok && fn != nil {
		fn(msg)
	}
}

func (a *AgentLoop) runSubagent(ctx context.Context, req tools.SubagentRequest) (string, error) {
	if a == nil || a.client == nil || a.sandbox == nil {
		return "", errors.New("subagent is not initialized")
	}

	subReg := tools.NewRegistry()
	subReg.Register(tools.NewListDirTool(a.sandbox))
	subReg.Register(tools.NewReadFileTool(a.sandbox))
	subReg.Register(tools.NewSearchTool(a.sandbox))

	sysPrompt := subagentSystemPrompt
	if dir := a.sandbox.Dir(); dir != "" {
		sysPrompt += "\nWorking directory: " + dir
	}

	subModel := a.model
	subMem := memory.NewContextManager(sysPrompt, subModel.Context, nil, subReg)

	sub := &AgentLoop{
		client:      a.client,
		parser:      parser.NewParser(parser.DefaultConventions...),
		tools:       subReg,
		memory:      subMem,
		sandbox:     a.sandbox,
		model:       subModel,
		ownsSandbox: false,
		isSubagent:  true,
		maxSteps:    subagentMaxSteps,
	}

	prompt := req.Task
	if req.Path != "" && req.Path != "." {
		prompt += "\nFocus on path: " + req.Path
	}

	subCtx, cancel := context.WithTimeout(ctx, subagentMaxDuration)
	defer cancel()

	ch, err := sub.Run(subCtx, prompt)
	if err != nil {
		return "", err
	}

	calls := 0
	var runErr error
	var done bool

	for ev := range ch {
		switch e := ev.(type) {
		case AgentEventToolCallStart:
			calls++
			emitStatus(ctx, fmt.Sprintf("subagent (#%d): %s...", calls, e.Call.Name))
		case AgentEventToolResult:
			if e.Call.Name != "" {
				if e.Result.MainArg != "" {
					emitStatus(ctx, fmt.Sprintf("subagent (#%d): %s %s", calls, e.Call.Name, e.Result.MainArg))
				} else {
					emitStatus(ctx, fmt.Sprintf("subagent (#%d): %s done", calls, e.Call.Name))
				}
			}
		case AgentEventStatus:
			emitStatus(ctx, "subagent: "+e.Message)
		case AgentEventError:
			runErr = e.Error
		case AgentEventDone:
			done = true
		}
	}

	if runErr != nil {
		return "", runErr
	}
	if subErr := subCtx.Err(); subErr != nil {
		return "", subErr
	}
	if !done {
		return "", errors.New("subagent stream ended unexpectedly")
	}
	return strings.TrimSpace(sub.finalText), nil
}

func (a *AgentLoop) executeToolCalls(ctx context.Context, turn agentTurn, out chan<- AgentEvent, trailingNote string, skipExec bool) bool {
	toolCtx := withStatusSink(ctx, out)
	for i, tc := range turn.toolCalls {
		select {
		case <-ctx.Done():
			return false
		default:
		}

		var result tools.ToolCallResult
		var err error
		if skipExec {
			result = tools.ToolCallResult{
				Content: "skipped duplicate tool call",
				Error:   true,
			}
		} else {
			result, err = a.callTool(toolCtx, tc)
			if err != nil {
				result = tools.ToolCallResult{
					Content: err.Error(),
					Error:   true,
				}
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

		memContent := result.Content
		if i == len(turn.toolCalls)-1 && trailingNote != "" {
			if memContent != "" {
				memContent += "\n"
			}
			memContent += trailingNote
		}
		if err := a.memory.AddToolMessage(tc.ID, memContent); err != nil {
			common.TrySend(ctx, out, AgentEvent(AgentEventError{Error: err}))
			return false
		}
	}
	return true
}

func (a *AgentLoop) callTool(ctx context.Context, tc parser.ToolCall) (tools.ToolCallResult, error) {
	t, schema, ok := a.tools.Lookup(tc.Name)
	if !ok {
		if hint := tools.SuggestName(tc.Name, a.tools.Names()); hint != "" {
			return tools.ToolCallResult{}, fmt.Errorf("error: unknown tool %q (did you mean %q?)", tc.Name, hint)
		}
		return tools.ToolCallResult{}, fmt.Errorf("error: unknown tool %q", tc.Name)
	}

	rawArgs := strings.TrimSpace(tc.Arguments)
	if rawArgs != "" && !json.Valid([]byte(rawArgs)) {
		if repaired := parser.RepairJSONControlChars(rawArgs); json.Valid([]byte(repaired)) {
			rawArgs = repaired
		}
	}

	prepared, err := schema.Prepare(json.RawMessage(rawArgs))
	if err != nil {
		return tools.ToolCallResult{}, fmt.Errorf("error: invalid arguments for %s: %w", tc.Name, err)
	}

	return t.Call(ctx, prepared)
}

func toolCallsSignature(calls []parser.ToolCall) string {
	var b strings.Builder
	for i, tc := range calls {
		if i > 0 {
			b.WriteByte('|')
		}
		b.WriteString(tc.Name)
		b.WriteByte(':')
		args := strings.TrimSpace(tc.Arguments)
		if args != "" {
			dec := json.NewDecoder(strings.NewReader(args))
			dec.UseNumber()
			var v any
			if err := dec.Decode(&v); err == nil {
				var extra any
				if errors.Is(dec.Decode(&extra), io.EOF) {
					if norm, mErr := json.Marshal(v); mErr == nil {
						args = string(norm)
					}
				}
			}
		}
		b.WriteString(args)
	}
	return b.String()
}

func isContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *openai.Error
	if errors.As(err, &apiErr) && apiErr.StatusCode == 400 {
		msg := strings.ToLower(apiErr.Error())
		return strings.Contains(msg, "context") ||
			strings.Contains(msg, "token") ||
			strings.Contains(msg, "n_ctx") ||
			strings.Contains(msg, "length") ||
			strings.Contains(msg, "too long")
	}
	return false
}

func stripReasoningTags(s string) string {
	for _, pair := range [2][2]string{
		{"<think>", "</think>"},
		{"<thought>", "</thought>"},
	} {
		for {
			start := strings.Index(s, pair[0])
			if start < 0 {
				break
			}
			endRel := strings.Index(s[start+len(pair[0]):], pair[1])
			if endRel < 0 {
				s = s[:start]
				break
			}
			end := start + len(pair[0]) + endRel + len(pair[1])
			s = s[:start] + s[end:]
		}
	}
	return strings.TrimSpace(s)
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
	default:
		return nil
	}
}
