package memory

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/openai/openai-go"
	"github.com/pragmaticcs/cawder/internal/core/tools"
)

const (
	ReservedBuffer       int64   = 8192
	highWatermarkRatio   float64 = 0.85
	lowWatermarkRatio    float64 = 0.60
	keepRecentRatio      float64 = 0.25
	keepRawExchanges     int     = 3
	minMaskOutputBytes   int     = 256
	maxMemoryPromptBytes int     = 4608
)

const compactionSystemPrompt = "You are summarizing an ongoing coding agent conversation so work can continue cleanly within a smaller context window. " +
	"Be concise, factual, and preserve: (1) the user's goal and constraints, (2) files inspected or modified (exact relative paths), " +
	"(3) key findings, command/test results, and remaining bugs, (4) failed approaches not to repeat, and (5) the immediate next step. " +
	"Do not invent file paths or output."

const compactionSystemPromptWithMemory = compactionSystemPrompt +
	"\n\nFormat your response with two sections:\n" +
	"[Summary]\nConcise task summary covering items 1-5.\n\n" +
	"[Durable Memory]\n" +
	"List ONLY long-lived repository or user facts useful across future unrelated sessions " +
	"(e.g. build/test commands, repo conventions, environment quirks) as `key: fact` lines " +
	"(lowercase slug keys like `build`, `testing`, `conventions`). " +
	"Do NOT include current bugs, task-specific edits, or next steps. " +
	"Write NONE if there are no new durable facts."

type exchange struct {
	start int // inclusive index into activeIdxs
	end   int // exclusive index into activeIdxs
}

type CompactionPlan struct {
	CompactEnd int
	Messages   []openai.ChatCompletionMessageParamUnion
}

type ContextManager struct {
	mu sync.RWMutex

	history        []Message
	baseSystem     string
	system         Message
	memoryPrompt   string
	longTerm       *LongTermStore
	session        *Session
	tools          *tools.Registry
	toolSchemaByte int
	toolSchemaVer  uint64

	maxTokens          int64
	reservedTokenCount int64
	lastPromptBytes    int64
	maskBefore         int
	activeStart        int
	estimator          *TokenEstimator
}

func NewContextManager(system string, maxTokens int, session *Session, registry *tools.Registry) *ContextManager {
	var msgs []Message
	if session != nil && len(session.history) > 0 {
		msgs = slices.Clone(session.history)
	}

	activeStart := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Compaction {
			activeStart = min(max(msgs[i].CompactedCount, 0), len(msgs))
			break
		}
	}

	var schemaVer uint64
	if registry != nil {
		schemaVer = registry.Version()
	}

	return &ContextManager{
		history:            msgs,
		baseSystem:         system,
		system:             Message{Role: RoleSystem, Content: system},
		session:            session,
		tools:              registry,
		toolSchemaByte:     computeToolSchemaBytes(registry),
		toolSchemaVer:      schemaVer,
		maxTokens:          int64(maxTokens),
		reservedTokenCount: ReservedBuffer,
		maskBefore:         activeStart,
		activeStart:        activeStart,
		estimator:          NewTokenEstimator(),
	}
}

func computeToolSchemaBytes(registry *tools.Registry) int {
	if registry == nil {
		return 0
	}
	defs := registry.ToOpenAI()
	if len(defs) == 0 {
		return 0
	}
	b, err := json.Marshal(defs)
	if err != nil {
		return 0
	}
	return len(b)
}

func (m *ContextManager) refreshToolSchemaLocked() {
	if m.tools == nil {
		return
	}
	if ver := m.tools.Version(); ver != m.toolSchemaVer {
		m.toolSchemaByte = computeToolSchemaBytes(m.tools)
		m.toolSchemaVer = ver
		if m.longTerm != nil && len(m.memoryPrompt) > m.memoryByteBudgetLocked() {
			m.refreshMemoryPromptLocked()
		}
	}
}

// SetLongTermMemory attaches a persistent memory store and loads a bounded
// snapshot into the system prompt. The snapshot stays static between compactions
// so local-model KV prefix caches remain valid across turns.
func (m *ContextManager) SetLongTermMemory(ltm *LongTermStore) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.longTerm = ltm
	m.refreshToolSchemaLocked()
	m.refreshMemoryPromptLocked()
}

// RefreshLongTermMemory reloads the persistent memory snapshot into the system
// prompt (useful after explicit user commands like /remember or /forget).
func (m *ContextManager) RefreshLongTermMemory() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshToolSchemaLocked()
	m.refreshMemoryPromptLocked()
}

func (m *ContextManager) memoryByteBudgetLocked() int {
	budget := m.effectiveBudgetLocked()
	if budget <= 0 {
		return maxMemoryPromptBytes
	}
	baseBytes := m.toolSchemaByte + Message{Role: RoleSystem, Content: m.baseSystem}.CharCount()
	baseTokens := m.estimator.Estimate(baseBytes)
	maxTokens := min(budget/10, max(0, (budget*6/10)-baseTokens))
	if maxTokens <= 0 {
		return 0
	}
	return min(maxMemoryPromptBytes, maxTokens*3)
}

func (m *ContextManager) refreshMemoryPromptLocked() {
	if m.longTerm == nil {
		m.memoryPrompt = ""
		m.system.Content = m.baseSystem
		return
	}
	m.memoryPrompt = m.longTerm.FormatForPrompt(m.memoryByteBudgetLocked())
	if m.memoryPrompt == "" {
		m.system.Content = m.baseSystem
		return
	}
	if strings.TrimSpace(m.baseSystem) == "" {
		m.system.Content = m.memoryPrompt
		return
	}
	m.system.Content = strings.TrimSpace(m.baseSystem) + "\n\n" + m.memoryPrompt
}

func (m *ContextManager) SetMaxTokens(maxTokens int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.maxTokens == int64(maxTokens) {
		return
	}
	m.maxTokens = int64(maxTokens)
	if m.longTerm != nil {
		m.refreshToolSchemaLocked()
		m.refreshMemoryPromptLocked()
	}
}

func (m *ContextManager) add(msg Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.history = append(m.history, msg)
	if m.session != nil {
		if err := m.session.Append(msg); err != nil {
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
	if usage.PromptTokens <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lastPromptBytes > 0 {
		m.estimator.Update(int(m.lastPromptBytes), int(usage.PromptTokens))
	}
}

func (m *ContextManager) TightenEstimator(factor float64) {
	m.estimator.Tighten(factor)
}

func (m *ContextManager) effectiveBudgetLocked() int {
	reserved := min(m.reservedTokenCount, max(m.maxTokens/4, 0))
	return int(max(m.maxTokens-reserved, 0))
}

func (m *ContextManager) latestActiveCompactionLocked() (string, bool) {
	for i := len(m.history) - 1; i >= m.activeStart; i-- {
		if m.history[i].Compaction {
			return m.history[i].Content, true
		}
	}
	return "", false
}

func (m *ContextManager) activeExchangesLocked() ([]int, []exchange) {
	activeIdxs := make([]int, 0, max(0, len(m.history)-m.activeStart))
	for i := m.activeStart; i < len(m.history); i++ {
		if !m.history[i].Compaction {
			activeIdxs = append(activeIdxs, i)
		}
	}

	var exchanges []exchange
	for k := 0; k < len(activeIdxs); {
		msg := m.history[activeIdxs[k]]
		if msg.Role == RoleAssistant && len(msg.ToolCalls) > 0 {
			end := k + 1
			for end < len(activeIdxs) && m.history[activeIdxs[end]].Role == RoleTool {
				end++
			}
			exchanges = append(exchanges, exchange{start: k, end: end})
			k = end
			continue
		}
		exchanges = append(exchanges, exchange{start: k, end: k + 1})
		k++
	}
	return activeIdxs, exchanges
}

func (m *ContextManager) buildPromptLocked(activeIdxs []int, exchanges []exchange, startEx, maskBefore int) []Message {
	sysMsg := m.system
	if summary, ok := m.latestActiveCompactionLocked(); ok && summary != "" {
		sysMsg.Content += "\n\n[Previous conversation summary]\n" + summary
	}

	if startEx >= len(exchanges) {
		return []Message{sysMsg}
	}

	callTargets := make(map[string]string)
	for _, idx := range activeIdxs {
		msg := m.history[idx]
		if msg.Role == RoleAssistant {
			for _, tc := range msg.ToolCalls {
				if tc.ID != "" {
					callTargets[tc.ID] = formatCallTarget(tc)
				}
			}
		}
	}

	firstActiveHistIdx := activeIdxs[exchanges[startEx].start]
	bodyCap := 2 + len(activeIdxs) - exchanges[startEx].start
	msgs := make([]Message, 0, bodyCap)
	msgs = append(msgs, sysMsg)

	// Pin the active user goal when pruning/compaction cuts into the middle of a multi-step task.
	// This keeps both the task instructions intact and the role sequence valid (System -> User -> Assistant).
	if m.history[firstActiveHistIdx].Role != RoleUser {
		for i := firstActiveHistIdx - 1; i >= 0; i-- {
			if m.history[i].Compaction {
				continue
			}
			if m.history[i].Role == RoleUser {
				msgs = append(msgs, m.history[i])
				break
			}
		}
	}

	for _, ex := range exchanges[startEx:] {
		for k := ex.start; k < ex.end; k++ {
			histIdx := activeIdxs[k]
			msg := m.history[histIdx]
			if msg.Role == RoleTool && histIdx < maskBefore && len(msg.Content) > minMaskOutputBytes {
				msg.Content = maskedToolStub(msg.ToolCallID, len(msg.Content), callTargets)
			}
			msgs = append(msgs, msg)
		}
	}
	return sanitizeToolMessages(msgs)
}

func (m *ContextManager) estimatePromptTokensLocked(msgs []Message) int {
	totalBytes := m.toolSchemaByte
	for _, msg := range msgs {
		totalBytes += msg.CharCount()
	}
	return m.estimator.Estimate(totalBytes)
}

// NeedsCompaction checks if the active prompt exceeds the high watermark even after
// advancing observation masking, and returns a compaction plan if older exchanges can be summarized.
func (m *ContextManager) NeedsCompaction() (CompactionPlan, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.refreshToolSchemaLocked()

	budget := m.effectiveBudgetLocked()
	if budget <= 0 {
		return CompactionPlan{}, false
	}
	activeIdxs, exchanges := m.activeExchangesLocked()
	if len(exchanges) < 2 {
		return CompactionPlan{}, false
	}

	highWatermark := int(float64(budget) * highWatermarkRatio)
	lowWatermark := int(float64(budget) * lowWatermarkRatio)

	msgs := m.buildPromptLocked(activeIdxs, exchanges, 0, m.maskBefore)
	if m.estimatePromptTokensLocked(msgs) <= highWatermark {
		return CompactionPlan{}, false
	}

	// Stage 1: try zero-cost observation masking before spending an LLM call on compaction.
	safeKeep := max(1, min(keepRawExchanges, len(exchanges)))
	maskLimit := len(exchanges) - safeKeep
	for exIdx := 0; exIdx < maskLimit; exIdx++ {
		nextMask := activeIdxs[exchanges[exIdx].end-1] + 1
		if nextMask <= m.maskBefore {
			continue
		}
		m.maskBefore = nextMask
		msgs = m.buildPromptLocked(activeIdxs, exchanges, 0, m.maskBefore)
		if m.estimatePromptTokensLocked(msgs) <= lowWatermark {
			return CompactionPlan{}, false
		}
	}
	if m.estimatePromptTokensLocked(msgs) <= highWatermark {
		return CompactionPlan{}, false
	}

	// Stage 2: keep ~25% of budget raw at the tail and summarize the older portion.
	keepTarget := max(1, int(float64(budget)*keepRecentRatio))
	keptTokens := 0
	splitEx := len(exchanges) - 1
	for i := len(exchanges) - 1; i >= 1; i-- {
		ex := exchanges[i]
		for k := ex.start; k < ex.end; k++ {
			keptTokens += m.estimator.EstimateMessage(m.history[activeIdxs[k]])
		}
		splitEx = i
		if keptTokens >= keepTarget {
			break
		}
	}
	if splitEx < 1 {
		return CompactionPlan{}, false
	}

	sysPrompt := compactionSystemPrompt
	if m.longTerm != nil {
		sysPrompt = compactionSystemPromptWithMemory
		if keys := m.longTerm.Keys("project"); len(keys) > 0 {
			sysPrompt += "\nAlready stored project memory keys (omit unless genuinely new): " + strings.Join(keys, ", ")
		}
	}

	compactEnd := activeIdxs[exchanges[splitEx].start]
	transcriptBudget := max(256, int(float64(budget)*0.65)-m.estimator.EstimateString(sysPrompt))
	transcript := m.buildCompactionTranscriptLocked(activeIdxs[:exchanges[splitEx].start], transcriptBudget)
	if transcript == "" {
		return CompactionPlan{}, false
	}

	return CompactionPlan{
		CompactEnd: compactEnd,
		Messages: []openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage(sysPrompt),
			openai.UserMessage(transcript),
		},
	}, true
}

func (m *ContextManager) buildCompactionTranscriptLocked(idxs []int, maxTranscriptTokens int) string {
	callTargets := make(map[string]string)
	for _, idx := range idxs {
		msg := m.history[idx]
		if msg.Role == RoleAssistant {
			for _, tc := range msg.ToolCalls {
				if tc.ID != "" {
					callTargets[tc.ID] = formatCallTarget(tc)
				}
			}
		}
	}

	var sections []string
	if summary, ok := m.latestActiveCompactionLocked(); ok && summary != "" {
		sections = append(sections, "[Prior summary]\n"+summary)
	}
	for _, idx := range idxs {
		msg := m.history[idx]
		switch msg.Role {
		case RoleUser:
			sections = append(sections, "USER:\n"+truncateUTF8(msg.Content, 2000))
		case RoleAssistant:
			var b strings.Builder
			b.WriteString("ASSISTANT:")
			if msg.Content != "" {
				b.WriteByte('\n')
				b.WriteString(truncateUTF8(msg.Content, 1500))
			}
			for _, tc := range msg.ToolCalls {
				fmt.Fprintf(&b, "\n[tool_call %s %s]", tc.Name, truncateUTF8(tc.Arguments, 300))
			}
			sections = append(sections, b.String())
		case RoleTool:
			content := msg.Content
			if idx < m.maskBefore && len(content) > minMaskOutputBytes {
				content = maskedToolStub(msg.ToolCallID, len(content), callTargets)
			} else {
				content = truncateUTF8(content, 800)
			}
			target := callTargets[msg.ToolCallID]
			if target == "" {
				target = msg.ToolCallID
			}
			sections = append(sections, fmt.Sprintf("TOOL (%s):\n%s", target, content))
		}
	}

	if len(sections) == 0 {
		return ""
	}

	var kept []string
	tokens := 0
	for i := len(sections) - 1; i >= 0; i-- {
		t := m.estimator.EstimateString(sections[i])
		if len(kept) > 0 && tokens+t > maxTranscriptTokens {
			break
		}
		kept = append(kept, sections[i])
		tokens += t
	}
	slices.Reverse(kept)
	return strings.Join(kept, "\n\n---\n\n")
}

func (m *ContextManager) ApplyCompaction(compactEnd int, rawSummary string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	var summary string
	var extracted map[string]string
	if m.longTerm != nil {
		summary, extracted = parseCompactionOutput(rawSummary)
	} else {
		summary = strings.TrimSpace(rawSummary)
	}
	if summary == "" {
		return nil
	}

	if compactEnd <= m.activeStart || compactEnd > len(m.history) {
		return nil
	}
	msg := Message{
		Role:           RoleAssistant,
		Content:        summary,
		Compaction:     true,
		CompactedCount: compactEnd,
	}
	m.history = append(m.history, msg)
	m.activeStart = compactEnd
	m.maskBefore = max(m.maskBefore, compactEnd)

	if m.longTerm != nil {
		if len(extracted) > 0 {
			_ = m.longTerm.SaveExtracted(extracted)
		}
		m.refreshMemoryPromptLocked()
	}

	if m.session != nil {
		if err := m.session.Append(msg); err != nil {
			return fmt.Errorf("persist compaction: %w", err)
		}
	}
	return nil
}

func parseCompactionOutput(raw string) (summary string, memories map[string]string) {
	raw = strings.ReplaceAll(strings.TrimSpace(raw), "\r\n", "\n")
	if raw == "" {
		return "", nil
	}

	const (
		modeInit = iota
		modeSummary
		modeMemory
	)
	mode := modeInit
	var sumLines, memLines []string

	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		norm := strings.Trim(strings.TrimLeft(trimmed, "#* "), ":* ")
		switch {
		case strings.EqualFold(norm, "[Summary]") || (strings.HasPrefix(trimmed, "#") && strings.EqualFold(norm, "Summary")):
			mode = modeSummary
		case strings.EqualFold(norm, "[Durable Memory]") || (strings.HasPrefix(trimmed, "#") && strings.EqualFold(norm, "Durable Memory")):
			mode = modeMemory
		case mode == modeMemory:
			memLines = append(memLines, line)
		default:
			sumLines = append(sumLines, line)
		}
	}

	summary = strings.TrimSpace(strings.Join(sumLines, "\n"))
	memories = parseDurableMemoryLines(memLines)
	return summary, memories
}

func parseDurableMemoryLines(lines []string) map[string]string {
	var out map[string]string
	for _, line := range lines {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		if after, ok := strings.CutPrefix(s, "- "); ok {
			s = strings.TrimSpace(after)
		} else if after, ok := strings.CutPrefix(s, "* "); ok {
			s = strings.TrimSpace(after)
		}
		if s == "" || strings.EqualFold(s, "none") || strings.EqualFold(s, "none.") ||
			strings.EqualFold(s, "(none)") || strings.EqualFold(s, "n/a") {
			continue
		}
		colon := strings.IndexByte(s, ':')
		if colon <= 0 {
			continue
		}
		rawKey := strings.Trim(strings.TrimSpace(s[:colon]), "`*\"'")
		if len(rawKey) > 32 || strings.ContainsAny(rawKey, ".,;!?/()") {
			continue
		}
		fact := strings.TrimSpace(s[colon+1:])
		if len(fact) < 4 || strings.HasPrefix(fact, "//") || strings.EqualFold(fact, "none") {
			continue
		}
		key, err := normalizeMemoryKey(rawKey)
		if err != nil {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		if prev, exists := out[key]; exists {
			out[key] = prev + "; " + fact
		} else {
			out[key] = fact
		}
	}
	return out
}

// ForceShrink tightens estimation and discards at least a quarter of older active exchanges
// when the backend rejects a prompt with a context-overflow error.
func (m *ContextManager) ForceShrink() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.estimator.Tighten(0.80)
	activeIdxs, exchanges := m.activeExchangesLocked()
	if len(exchanges) == 0 {
		return false
	}

	changed := false
	lastMask := activeIdxs[exchanges[len(exchanges)-1].start]
	if m.maskBefore < lastMask {
		m.maskBefore = lastMask
		changed = true
	}

	if len(exchanges) > 1 {
		dropEx := max(1, len(exchanges)/4)
		if dropEx >= len(exchanges) {
			dropEx = len(exchanges) - 1
		}
		newStart := activeIdxs[exchanges[dropEx].start]
		if newStart > m.activeStart {
			m.activeStart = newStart
			m.maskBefore = max(m.maskBefore, newStart)
			changed = true
		}
	}
	return changed
}

func (m *ContextManager) Context() ([]openai.ChatCompletionMessageParamUnion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.refreshToolSchemaLocked()

	ctx, err := m.assembleContextLocked()
	if err != nil {
		return nil, err
	}

	byteCount := m.toolSchemaByte
	out := make([]openai.ChatCompletionMessageParamUnion, 0, len(ctx))
	for _, msg := range ctx {
		byteCount += msg.CharCount()
		p, err := msg.ToOpenAI()
		if err != nil {
			return nil, fmt.Errorf("convert message (role=%s): %w", msg.Role, err)
		}
		out = append(out, p)
	}

	m.lastPromptBytes = int64(byteCount)
	return out, nil
}

func (m *ContextManager) assembleContextLocked() ([]Message, error) {
	budget := m.effectiveBudgetLocked()
	activeIdxs, exchanges := m.activeExchangesLocked()
	if len(exchanges) == 0 {
		msgs := m.buildPromptLocked(activeIdxs, exchanges, 0, m.maskBefore)
		return m.fitToBudgetLocked(msgs, budget)
	}

	highWatermark := int(float64(budget) * highWatermarkRatio)
	lowWatermark := int(float64(budget) * lowWatermarkRatio)

	// Fast path: keep activeStart and maskBefore static so vLLM/llama.cpp KV prefix stays hot.
	msgs := m.buildPromptLocked(activeIdxs, exchanges, 0, m.maskBefore)
	if m.estimatePromptTokensLocked(msgs) <= highWatermark {
		return msgs, nil
	}

	// Stage 1: advance monotonic observation masking across older exchanges in one batch.
	safeKeep := max(1, min(keepRawExchanges, len(exchanges)))
	maskLimit := len(exchanges) - safeKeep
	for exIdx := 0; exIdx < maskLimit; exIdx++ {
		nextMask := activeIdxs[exchanges[exIdx].end-1] + 1
		if nextMask <= m.maskBefore {
			continue
		}
		m.maskBefore = nextMask
		msgs = m.buildPromptLocked(activeIdxs, exchanges, 0, m.maskBefore)
		if m.estimatePromptTokensLocked(msgs) <= lowWatermark {
			return msgs, nil
		}
	}
	if m.estimatePromptTokensLocked(msgs) <= budget {
		return msgs, nil
	}

	// Stage 2: allow masking up to everything except the very last exchange.
	if len(exchanges) > 1 {
		for exIdx := max(0, maskLimit); exIdx < len(exchanges)-1; exIdx++ {
			nextMask := activeIdxs[exchanges[exIdx].end-1] + 1
			if nextMask <= m.maskBefore {
				continue
			}
			m.maskBefore = nextMask
			msgs = m.buildPromptLocked(activeIdxs, exchanges, 0, m.maskBefore)
			if m.estimatePromptTokensLocked(msgs) <= budget {
				return msgs, nil
			}
		}
	}

	// Stage 3: deterministic exchange pruning fallback (preserving at least the latest exchange).
	for startEx := 1; startEx < len(exchanges); startEx++ {
		m.activeStart = activeIdxs[exchanges[startEx].start]
		m.maskBefore = max(m.maskBefore, m.activeStart)
		msgs = m.buildPromptLocked(activeIdxs, exchanges, startEx, m.maskBefore)
		if m.estimatePromptTokensLocked(msgs) <= lowWatermark ||
			(startEx == len(exchanges)-1 && m.estimatePromptTokensLocked(msgs) <= budget) {
			return msgs, nil
		}
	}

	// Stage 4: single huge exchange still exceeds budget — head+tail trim oversized outputs in prompt view.
	return m.fitToBudgetLocked(msgs, budget)
}

func (m *ContextManager) fitToBudgetLocked(msgs []Message, budget int) ([]Message, error) {
	if m.estimatePromptTokensLocked(msgs) <= budget {
		return msgs, nil
	}

	fitted := slices.Clone(msgs)
	baseBytes := m.toolSchemaByte + fitted[0].CharCount()
	if m.estimator.Estimate(baseBytes) > budget {
		return nil, fmt.Errorf("context too small for system prompt and tools (budget=%d tokens)", budget)
	}

	for _, pass := range []Role{RoleTool, ""} {
		for i := 1; i < len(fitted); i++ {
			if m.estimatePromptTokensLocked(fitted) <= budget {
				return fitted, nil
			}
			if pass != "" && fitted[i].Role != pass {
				continue
			}
			if len(fitted[i].Content) > 256 {
				overTokens := m.estimatePromptTokensLocked(fitted) - budget
				if overTokens <= 0 {
					return fitted, nil
				}
				cutBytes := max(512, overTokens*4)
				target := max(128, len(fitted[i].Content)-cutBytes)
				fitted[i].Content = headTailTruncate(fitted[i].Content, target)
			}
			if pass == "" && len(fitted[i].ToolCalls) > 0 {
				var cloned []ToolCall
				for j := range fitted[i].ToolCalls {
					overTokens := m.estimatePromptTokensLocked(fitted) - budget
					if overTokens <= 0 {
						return fitted, nil
					}
					if len(fitted[i].ToolCalls[j].Arguments) <= 256 {
						continue
					}
					if cloned == nil {
						cloned = slices.Clone(fitted[i].ToolCalls)
						fitted[i].ToolCalls = cloned
					}
					cutBytes := max(512, overTokens*4)
					target := max(128, len(cloned[j].Arguments)-cutBytes)
					cloned[j].Arguments = truncateJSONArgs(cloned[j].Arguments, target)
				}
			}
		}
	}

	if m.estimatePromptTokensLocked(fitted) > budget {
		return nil, fmt.Errorf("context too small for prompt (budget=%d tokens)", budget)
	}
	return fitted, nil
}

func truncateJSONArgs(raw string, target int) string {
	wrapper, err := json.Marshal(struct {
		Truncated string `json:"_truncated"`
	}{Truncated: headTailTruncate(raw, max(64, target))})
	if err == nil && len(wrapper) < len(raw) {
		return string(wrapper)
	}
	return `{"_truncated":true}`
}

func sanitizeToolMessages(msgs []Message) []Message {
	out := make([]Message, 0, len(msgs))
	var pending []string
	pendingSet := make(map[string]bool)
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
		clear(pendingSet)
		clear(answered)
	}

	for _, msg := range msgs {
		if msg.Role == RoleTool {
			if len(pending) == 0 || !pendingSet[msg.ToolCallID] || answered[msg.ToolCallID] {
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
					pendingSet[tc.ID] = true
				}
			}
		}
	}
	flushPending()
	return out
}

func formatCallTarget(tc ToolCall) string {
	var obj map[string]any
	if err := json.Unmarshal([]byte(tc.Arguments), &obj); err == nil {
		for _, key := range []string{"path", "command", "query", "cwd"} {
			if s, ok := obj[key].(string); ok && s != "" {
				return fmt.Sprintf("%s(%s=%q)", tc.Name, key, truncateUTF8(s, 48))
			}
		}
		for _, key := range slices.Sorted(maps.Keys(obj)) {
			if s, ok := obj[key].(string); ok && s != "" {
				return fmt.Sprintf("%s(%s=%q)", tc.Name, key, truncateUTF8(s, 48))
			}
		}
	}
	return tc.Name
}

func maskedToolStub(toolCallID string, byteLen int, callTargets map[string]string) string {
	if target := callTargets[toolCallID]; target != "" {
		return fmt.Sprintf("[output omitted: %s, %d bytes; re-run if needed]", target, byteLen)
	}
	return fmt.Sprintf("[output omitted: %d bytes]", byteLen)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 3 {
		return "..."
	}
	cut := maxBytes - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func headTailTruncate(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const markerFmt = "\n[... omitted %d bytes ...]\n"
	if maxBytes <= 64 {
		return truncateUTF8(s, maxBytes)
	}
	usable := maxBytes - 40
	headLen := usable / 4
	tailLen := usable - headLen
	for headLen > 0 && !utf8.RuneStart(s[headLen]) {
		headLen--
	}
	tailStart := len(s) - tailLen
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	omitted := max(0, tailStart-headLen)
	return s[:headLen] + fmt.Sprintf(markerFmt, omitted) + s[tailStart:]
}

func (m *ContextManager) GetTokenCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.refreshToolSchemaLocked()
	activeIdxs, exchanges := m.activeExchangesLocked()
	msgs := m.buildPromptLocked(activeIdxs, exchanges, 0, m.maskBefore)
	return m.estimatePromptTokensLocked(msgs)
}

func (m *ContextManager) EstimateTokens(chars int) int {
	return m.estimator.Estimate(chars)
}

func (m *ContextManager) EstimateString(s string) int {
	return m.estimator.EstimateString(s)
}

func (m *ContextManager) LastPromptTokenEstimate() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.estimator.Estimate(int(m.lastPromptBytes))
}
