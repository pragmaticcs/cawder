package parser

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/openai/openai-go"
)

type Convention struct {
	Name  string
	Start string
	End   string
}

var DefaultConventions = []Convention{
	{Name: "hermes", Start: "<tool_call>", End: "</tool_call>"},
	{Name: "mistral", Start: "[TOOL_CALLS]", End: ""},
	{Name: "qwen3_xml", Start: "<function=", End: "</function>"},
}

const (
	nativeConventionName     = "native"
	thinkStartTag            = "<think>"
	thinkEndTag              = "</think>"
	thoughtStartTag          = "<thought>"
	thoughtEndTag            = "</thought>"
	DefaultMaxCaptureBytes   = 8 * 1024 * 1024
	streamToolNameProbeBytes = 256
)

func longestStartPrefixSuffix(s, marker string) int {
	n := min(len(s), len(marker))
	for l := n; l > 0; l-- {
		if s[len(s)-l:] == marker[:l] {
			return l
		}
	}
	return 0
}

type jsonBalanceScanner struct {
	stack       []byte
	inStr       bool
	escape      bool
	started     bool
	startOffset int
}

func (b *jsonBalanceScanner) reset() {
	b.stack = b.stack[:0]
	b.inStr = false
	b.escape = false
	b.started = false
	b.startOffset = 0
}

func (b *jsonBalanceScanner) feed(s string, captureBaseLen int) int {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if b.inStr {
			switch {
			case b.escape:
				b.escape = false
			case c == '\\':
				b.escape = true
			case c == '"':
				b.inStr = false
			}
			continue
		}
		switch c {
		case '"':
			if b.started {
				b.inStr = true
			}
		case '{':
			if !b.started {
				b.started = true
				b.startOffset = captureBaseLen + i
			}
			b.stack = append(b.stack, '}')
		case '[':
			if !b.started {
				b.started = true
				b.startOffset = captureBaseLen + i
			}
			b.stack = append(b.stack, ']')
		case '}', ']':
			if len(b.stack) > 0 {
				if b.stack[len(b.stack)-1] == c {
					b.stack = b.stack[:len(b.stack)-1]
				} else {
					matched := -1
					for k := len(b.stack) - 1; k >= 0; k-- {
						if b.stack[k] == c {
							matched = k
							break
						}
					}
					if matched >= 0 {
						b.stack = b.stack[:matched]
					} else {
						b.stack = b.stack[:len(b.stack)-1]
					}
				}
				if b.started && len(b.stack) == 0 {
					return i
				}
			}
		}
	}
	return -1
}

// feedScan tracks string/brace state across one or more top-level JSON values
// without stopping at the first balanced closing delimiter.
func (b *jsonBalanceScanner) feedScan(s string) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if b.inStr {
			switch {
			case b.escape:
				b.escape = false
			case c == '\\':
				b.escape = true
			case c == '"':
				b.inStr = false
			}
			continue
		}
		switch c {
		case '"':
			if b.started {
				b.inStr = true
			}
		case '{':
			b.started = true
			b.stack = append(b.stack, '}')
		case '[':
			b.started = true
			b.stack = append(b.stack, ']')
		case '}', ']':
			if len(b.stack) > 0 {
				if b.stack[len(b.stack)-1] == c {
					b.stack = b.stack[:len(b.stack)-1]
				} else {
					for k := len(b.stack) - 1; k >= 0; k-- {
						if b.stack[k] == c {
							b.stack = b.stack[:k]
							break
						}
					}
				}
				if len(b.stack) == 0 {
					b.started = false
				}
			}
		}
	}
}

type ToolCallDeltaRaw struct {
	Index     int64
	ID        string
	Name      string
	Arguments string
}

type scanState int

const (
	stateScanning scanState = iota
	stateCapturing
	stateThinking
)

type captureMode int

const (
	captureUnknown captureMode = iota
	captureJSON
	captureXML
	captureRaw
)

type nativeCall struct {
	index        int
	id           string
	name         string
	args         strings.Builder
	started      bool
	startEmitted bool
	deltaSent    int
	overflowed   bool
	done         bool
}

type Parser struct {
	conventions     []Convention
	MaxCaptureBytes int

	// text-scanning state
	state            scanState
	pending          string
	sawNonWSContent  bool
	atLineStart      bool
	seenLineNonSpace bool
	inCodeFence      bool
	fenceLead        string
	justClosedThink  bool
	thinkEnd         string
	activeConv       *Convention
	capture          strings.Builder
	captureScanned   int
	captureMinClose  int
	captureMode      captureMode
	captureBal       jsonBalanceScanner
	captureScanPos   int
	balancer         jsonBalanceScanner
	textSeq          int
	textStartEmitted bool
	textStartName    string
	textStartID      string
	textDeltaSent    int

	// native tool_calls state
	nativeOrder    []*nativeCall
	nativeByIdx    map[int64]*nativeCall
	nativeIDOwners map[string]int
	usedNative     map[int]bool
	nextNative     int

	finishReason string
	finished     bool
}

func NewParser(conventions ...Convention) *Parser {
	if conventions == nil {
		conventions = DefaultConventions
	}
	filtered := make([]Convention, 0, len(conventions))
	for _, c := range conventions {
		if c.Start != "" {
			filtered = append(filtered, c)
		}
	}
	return &Parser{
		conventions:     filtered,
		MaxCaptureBytes: DefaultMaxCaptureBytes,
		atLineStart:     true,
		nativeByIdx:     make(map[int64]*nativeCall),
		nativeIDOwners:  make(map[string]int),
		usedNative:      make(map[int]bool),
	}
}

func (p *Parser) Reset() {
	convs := p.conventions
	maxBytes := p.MaxCaptureBytes
	*p = Parser{
		conventions:     convs,
		MaxCaptureBytes: maxBytes,
		atLineStart:     true,
		nativeByIdx:     make(map[int64]*nativeCall),
		nativeIDOwners:  make(map[string]int),
		usedNative:      make(map[int]bool),
	}
}

func (p *Parser) Feed(chunk openai.ChatCompletionChunk) []Event {
	if len(chunk.Choices) == 0 {
		return nil
	}
	choice := chunk.Choices[0]
	delta := choice.Delta

	var toolCalls []ToolCallDeltaRaw
	for _, tc := range delta.ToolCalls {
		args := tc.Function.Arguments
		if args == "" {
			raw := strings.TrimSpace(tc.Function.JSON.Arguments.Raw())
			if raw != "" && raw != "null" && (raw[0] == '{' || raw[0] == '[') {
				args = raw
			}
		}
		toolCalls = append(toolCalls, ToolCallDeltaRaw{
			Index:     tc.Index,
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: args,
		})
	}
	if len(toolCalls) == 0 && (delta.FunctionCall.Name != "" || delta.FunctionCall.Arguments != "") {
		toolCalls = append(toolCalls, ToolCallDeltaRaw{
			Index:     0,
			Name:      delta.FunctionCall.Name,
			Arguments: delta.FunctionCall.Arguments,
		})
	}

	return p.FeedDelta(delta.Content, extractReasoning(delta), toolCalls, choice.FinishReason)
}

func extractReasoning(delta openai.ChatCompletionChunkChoiceDelta) string {
	for _, key := range []string{"reasoning_content", "reasoning", "reasoning_text", "thinking"} {
		f, ok := delta.JSON.ExtraFields[key]
		if !ok {
			continue
		}
		raw := f.Raw()
		if raw == "" || raw == "null" {
			continue
		}
		var s string
		if err := json.Unmarshal([]byte(raw), &s); err == nil && s != "" {
			return s
		}
	}

	rawJSON := delta.RawJSON()
	if rawJSON == "" || rawJSON == "null" {
		return ""
	}
	var fields struct {
		ReasoningContent string `json:"reasoning_content"`
		Reasoning        string `json:"reasoning"`
		ReasoningText    string `json:"reasoning_text"`
		Thinking         string `json:"thinking"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &fields); err != nil {
		return ""
	}
	for _, s := range []string{fields.ReasoningContent, fields.Reasoning, fields.ReasoningText, fields.Thinking} {
		if s != "" {
			return s
		}
	}
	return ""
}

func (p *Parser) FeedDelta(content, reasoning string, toolCalls []ToolCallDeltaRaw, finishReason string) []Event {
	var events []Event

	if reasoning != "" {
		events = append(events, Event{Type: ParserEventReasoning, Text: reasoning})
	}
	if content != "" {
		events = append(events, p.scanText(content)...)
	}
	for _, tc := range toolCalls {
		events = append(events, p.feedNativeToolCall(tc)...)
	}
	if finishReason != "" {
		events = append(events, p.finalizeTurn(finishReason)...)
	}
	return events
}

func (p *Parser) Finalize() []Event {
	return p.finalizeTurn(p.finishReason)
}

type textLineCursor struct {
	sawNonWS    bool
	atLineStart bool
	seenNonWS   bool
	inCodeFence bool
	fenceLead   string
}

func (c *textLineCursor) advanceByte(b byte) {
	switch b {
	case '\n':
		c.atLineStart = true
		c.seenNonWS = false
		c.fenceLead = ""
	case '\r':
	case ' ', '\t':
		if c.seenNonWS {
			c.atLineStart = false
		}
	default:
		c.sawNonWS = true
		c.atLineStart = false
		if !c.seenNonWS {
			if b == '`' || b == '~' {
				if c.fenceLead == "" || c.fenceLead[0] == b {
					c.fenceLead += string(b)
					if len(c.fenceLead) == 3 {
						c.inCodeFence = !c.inCodeFence
						c.seenNonWS = true
						c.fenceLead = ""
					}
					return
				}
			}
			c.seenNonWS = true
			c.fenceLead = ""
		}
	}
}

func (p *Parser) lineCursor() textLineCursor {
	return textLineCursor{
		sawNonWS:    p.sawNonWSContent,
		atLineStart: p.atLineStart,
		seenNonWS:   p.seenLineNonSpace,
		inCodeFence: p.inCodeFence,
		fenceLead:   p.fenceLead,
	}
}

func (p *Parser) saveLineCursor(c textLineCursor) {
	p.sawNonWSContent = c.sawNonWS
	p.atLineStart = c.atLineStart
	p.seenLineNonSpace = c.seenNonWS
	p.inCodeFence = c.inCodeFence
	p.fenceLead = c.fenceLead
}

func (p *Parser) emitFlushedText(events []Event, text string) []Event {
	if text == "" {
		return events
	}
	cur := p.lineCursor()
	for i := 0; i < len(text); i++ {
		cur.advanceByte(text[i])
	}
	p.saveLineCursor(cur)
	if strings.TrimSpace(text) != "" {
		p.justClosedThink = false
	}
	return append(events, Event{Type: ParserEventText, Text: text})
}

func (p *Parser) findThinkOpener(buf string) (idx, startLen int, endTag string) {
	cur := p.lineCursor()
	justClosed := p.justClosedThink

	for i := 0; i < len(buf); i++ {
		canMatch := !cur.inCodeFence && (!cur.sawNonWS || cur.atLineStart || justClosed)
		if canMatch && buf[i] == '<' {
			rest := buf[i:]
			if strings.HasPrefix(rest, thinkStartTag) {
				return i, len(thinkStartTag), thinkEndTag
			}
			if strings.HasPrefix(rest, thoughtStartTag) {
				return i, len(thoughtStartTag), thoughtEndTag
			}
		}
		cur.advanceByte(buf[i])
		if buf[i] != ' ' && buf[i] != '\t' && buf[i] != '\r' && buf[i] != '\n' {
			justClosed = false
		}
	}
	return -1, 0, ""
}

func (p *Parser) scanText(s string) []Event {
	var events []Event
	for len(s) > 0 {
		if p.state == stateThinking {
			p.pending += s
			s = ""
			if idx := strings.Index(p.pending, p.thinkEnd); idx >= 0 {
				if idx > 0 {
					events = append(events, Event{Type: ParserEventReasoning, Text: p.pending[:idx]})
				}
				s = p.pending[idx+len(p.thinkEnd):]
				p.pending = ""
				p.thinkEnd = ""
				p.justClosedThink = true
				p.state = stateScanning
				continue
			}
			holdBack := longestStartPrefixSuffix(p.pending, p.thinkEnd)
			if flush := p.pending[:len(p.pending)-holdBack]; flush != "" {
				events = append(events, Event{Type: ParserEventReasoning, Text: flush})
			}
			p.pending = p.pending[len(p.pending)-holdBack:]
			continue
		}

		if p.state == stateScanning {
			p.pending += s
			s = ""

			thinkIdx, thinkLen, thinkEnd := p.findThinkOpener(p.pending)
			startIdx, conv := p.findEarliestStart(p.pending)

			if thinkIdx >= 0 && (conv == nil || thinkIdx < startIdx) {
				if thinkIdx > 0 {
					events = p.emitFlushedText(events, p.pending[:thinkIdx])
				}
				s = p.pending[thinkIdx+thinkLen:]
				p.pending = ""
				p.thinkEnd = thinkEnd
				p.justClosedThink = false
				p.state = stateThinking
				continue
			}

			if conv != nil {
				if startIdx > 0 {
					events = p.emitFlushedText(events, p.pending[:startIdx])
				}
				s = p.pending[startIdx+len(conv.Start):]
				p.pending = ""
				p.justClosedThink = false
				p.state = stateCapturing
				p.activeConv = conv
				p.capture.Reset()
				p.captureScanned = 0
				p.captureMinClose = 0
				p.captureMode = captureUnknown
				p.captureBal.reset()
				p.captureScanPos = 0
				p.balancer.reset()
				p.textStartEmitted = false
				p.textStartName = ""
				p.textStartID = ""
				p.textDeltaSent = 0
				continue
			}

			holdBack := p.longestPendingMarkerPrefix()
			if flush := p.pending[:len(p.pending)-holdBack]; flush != "" {
				events = p.emitFlushedText(events, flush)
			}
			p.pending = p.pending[len(p.pending)-holdBack:]
			continue
		}

		conv := p.activeConv
		if conv.End != "" {
			p.capture.WriteString(s)
			s = ""
			captured := p.capture.String()
			searchFrom := max(p.captureMinClose, max(0, p.captureScanned-len(conv.End)+1))

			closed := false
			for searchFrom < len(captured) {
				idx := strings.Index(captured[searchFrom:], conv.End)
				if idx < 0 {
					break
				}
				closeAt := searchFrom + idx
				if p.canCloseCapture(conv, captured, closeAt) {
					body, leftover := captured[:closeAt], captured[closeAt+len(conv.End):]
					if p.textStartEmitted && p.textStartName == "" {
						if name, ok := detectStreamingToolName(conv, body); ok {
							p.textStartName = name
						}
					}
					if p.textStartEmitted && closeAt > p.textDeltaSent {
						events = append(events, Event{
							Type: ParserEventToolCallDelta,
							ToolCall: ToolCall{
								Index:      p.textSeq,
								ID:         p.textStartID,
								Name:       p.textStartName,
								Arguments:  body[p.textDeltaSent:],
								Source:     SourceText,
								Convention: conv.Name,
							},
						})
						p.textDeltaSent = closeAt
					}
					events = append(events, p.closeCapture(conv, body)...)
					s = leftover
					closed = true
					break
				}
				nextPos := closeAt + len(conv.End)
				if p.captureMode == captureJSON && nextPos > p.captureScanPos {
					p.captureBal.feedScan(captured[p.captureScanPos:nextPos])
					p.captureScanPos = nextPos
				}
				p.captureMinClose = nextPos
				searchFrom = nextPos
			}
			if closed {
				continue
			}

			p.captureScanned = len(captured)
			if len(captured) > p.MaxCaptureBytes {
				events = append(events, p.abortCapture(""))
				continue
			}
			events = append(events, p.emitStreamingTextToolEvents(conv, captured)...)
			continue
		}

		baseLen := p.capture.Len()
		if closeAt := p.balancer.feed(s, baseLen); closeAt >= 0 {
			p.capture.WriteString(s[:closeAt+1])
			leftover := s[closeAt+1:]
			captured := p.capture.String()
			if p.balancer.startOffset >= 0 && p.balancer.startOffset < len(captured) {
				bracketTok := captured[p.balancer.startOffset:]
				if bracketTok == "[ARGS]" || bracketTok == "[CALL_ID]" {
					p.balancer.reset()
					if len(captured) > p.MaxCaptureBytes {
						events = append(events, p.abortCapture(""))
						s = leftover
						continue
					}
					events = append(events, p.emitStreamingTextToolEvents(conv, captured)...)
					s = leftover
					continue
				}
			}

			if p.textStartEmitted && p.textStartName == "" {
				if name, ok := detectStreamingToolName(conv, captured); ok {
					p.textStartName = name
				}
			}
			if p.textStartEmitted && len(captured) > p.textDeltaSent {
				events = append(events, Event{
					Type: ParserEventToolCallDelta,
					ToolCall: ToolCall{
						Index:      p.textSeq,
						ID:         p.textStartID,
						Name:       p.textStartName,
						Arguments:  captured[p.textDeltaSent:],
						Source:     SourceText,
						Convention: conv.Name,
					},
				})
				p.textDeltaSent = len(captured)
			}
			events = append(events, p.closeCapture(conv, captured)...)
			s = leftover
			continue
		}

		p.capture.WriteString(s)
		s = ""
		captured := p.capture.String()
		if len(captured) > p.MaxCaptureBytes {
			events = append(events, p.abortCapture(""))
			continue
		}
		if !p.balancer.started && len(captured) > streamToolNameProbeBytes {
			events = append(events, p.abortCapture(fmt.Sprintf(
				"parser: %q marker was not followed by a valid tool call", conv.Name,
			)))
			continue
		}
		events = append(events, p.emitStreamingTextToolEvents(conv, captured)...)
	}
	return events
}

func (p *Parser) canCloseCapture(conv *Convention, captured string, closeAt int) bool {
	if p.captureMode == captureUnknown {
		mode, scanStart := detectCaptureMode(conv, captured[:closeAt])
		p.captureMode = mode
		p.captureScanPos = scanStart
	}

	switch p.captureMode {
	case captureJSON:
		if closeAt > p.captureScanPos {
			p.captureBal.feedScan(captured[p.captureScanPos:closeAt])
			p.captureScanPos = closeAt
		}
		return !p.captureBal.inStr && len(p.captureBal.stack) == 0
	case captureXML:
		return !xmlInsideOpenParam(captured[:closeAt])
	default:
		return true
	}
}

func detectCaptureMode(conv *Convention, prefix string) (captureMode, int) {
	if conv.Name == "qwen3_xml" {
		return captureXML, 0
	}
	i := skipWS(prefix, 0)
	if i >= len(prefix) {
		return captureUnknown, 0
	}
	if strings.HasPrefix(prefix[i:], "```") {
		nl := strings.IndexByte(prefix[i:], '\n')
		if nl < 0 {
			return captureUnknown, 0
		}
		i = skipWS(prefix, i+nl+1)
		if i >= len(prefix) {
			return captureUnknown, 0
		}
	}
	switch prefix[i] {
	case '{', '[':
		return captureJSON, i
	case '<':
		rest := prefix[i:]
		if strings.HasPrefix(rest, "<function=") {
			return captureXML, i
		}
		if len(rest) < len("<function=") && strings.HasPrefix("<function=", rest) {
			return captureUnknown, 0
		}
	}
	return captureRaw, i
}

func xmlInsideOpenParam(prefix string) bool {
	lastParam := strings.LastIndex(prefix, "<parameter=")
	if lastParam < 0 {
		return false
	}
	gt := strings.IndexByte(prefix[lastParam:], '>')
	if gt < 0 {
		return true
	}
	return !strings.Contains(prefix[lastParam+gt+1:], "</parameter>")
}

func (p *Parser) emitStreamingTextToolEvents(conv *Convention, captured string) []Event {
	var events []Event

	if !p.textStartEmitted {
		if conv.Name == "mistral" &&
			strings.Contains(captured, "[CALL_ID]") &&
			!strings.Contains(captured, "[ARGS]") &&
			!strings.Contains(captured, "{") &&
			len(captured) < streamToolNameProbeBytes {
			return nil
		}

		name, ok := detectStreamingToolName(conv, captured)
		if ok || len(captured) >= streamToolNameProbeBytes {
			p.textStartEmitted = true
			p.textStartName = name
			if conv.Name == "mistral" {
				p.textStartID = extractMistralStreamingID(captured)
			}
			events = append(events, Event{
				Type: ParserEventToolCallStart,
				ToolCall: ToolCall{
					Index:      p.textSeq,
					ID:         p.textStartID,
					Name:       name,
					Source:     SourceText,
					Convention: conv.Name,
				},
			})
		}
	} else if p.textStartName == "" {
		if name, ok := detectStreamingToolName(conv, captured); ok {
			p.textStartName = name
		}
	}

	if p.textStartEmitted {
		holdBack := 0
		if conv.End != "" {
			holdBack = longestStartPrefixSuffix(captured, conv.End)
		}
		safeEnd := len(captured) - holdBack
		if safeEnd > p.textDeltaSent {
			events = append(events, Event{
				Type: ParserEventToolCallDelta,
				ToolCall: ToolCall{
					Index:      p.textSeq,
					ID:         p.textStartID,
					Name:       p.textStartName,
					Arguments:  captured[p.textDeltaSent:safeEnd],
					Source:     SourceText,
					Convention: conv.Name,
				},
			})
			p.textDeltaSent = safeEnd
		}
	}
	return events
}

func (p *Parser) resetCaptureState() {
	p.state = stateScanning
	p.activeConv = nil
	p.capture.Reset()
	p.captureScanned = 0
	p.captureMinClose = 0
	p.captureMode = captureUnknown
	p.captureBal.reset()
	p.captureScanPos = 0
	p.balancer.reset()
	p.textStartEmitted = false
	p.textStartName = ""
	p.textStartID = ""
	p.textDeltaSent = 0
}

func (p *Parser) abortCapture(customErr string) Event {
	conv := p.activeConv
	text := conv.Start + p.capture.String()
	seq := p.textSeq
	started := p.textStartEmitted
	id := p.textStartID
	name := p.textStartName
	p.resetCaptureState()
	if started {
		p.textSeq++
	}
	if customErr == "" {
		customErr = fmt.Sprintf("parser: %q capture exceeded %d bytes with no closing marker found",
			conv.Name, p.MaxCaptureBytes)
	}
	return Event{
		Type: ParserEventToolCallError,
		Text: text,
		Err:  customErr,
		ToolCall: ToolCall{
			Index:      seq,
			ID:         id,
			Name:       name,
			Convention: conv.Name,
			Source:     SourceText,
		},
	}
}

func (p *Parser) findEarliestStart(buf string) (int, *Convention) {
	bestIdx := -1
	var best *Convention
	for i := range p.conventions {
		c := &p.conventions[i]
		idx := strings.Index(buf, c.Start)
		if idx < 0 {
			continue
		}
		if bestIdx == -1 || idx < bestIdx || (idx == bestIdx && len(c.Start) > len(best.Start)) {
			bestIdx, best = idx, c
		}
	}
	if best == nil {
		return -1, nil
	}
	tail := buf[bestIdx:]
	for i := range p.conventions {
		o := &p.conventions[i]
		if o == best || len(o.Start) <= len(best.Start) {
			continue
		}
		if len(tail) < len(o.Start) && strings.HasPrefix(o.Start, tail) {
			return -1, nil
		}
	}
	return bestIdx, best
}

func (p *Parser) longestPendingMarkerPrefix() int {
	holdBack := 0
	for i := range p.conventions {
		if n := longestStartPrefixSuffix(p.pending, p.conventions[i].Start); n > holdBack {
			holdBack = n
		}
	}
	if !p.inCodeFence {
		for _, tag := range [2]string{thinkStartTag, thoughtStartTag} {
			if n := longestStartPrefixSuffix(p.pending, tag); n > holdBack {
				holdBack = n
			}
		}
	}
	return holdBack
}

func (p *Parser) closeCapture(conv *Convention, body string) []Event {
	alreadyStarted := p.textStartEmitted
	startSeq := p.textSeq
	startID := p.textStartID
	startName := p.textStartName
	p.resetCaptureState()

	parseInput := body
	if conv.Name == "qwen3_xml" {
		parseInput = conv.Start + body + conv.End
	}
	calls, err := parseToolCallBody(strings.TrimSpace(parseInput))
	if err == nil && len(calls) == 0 {
		err = fmt.Errorf("parser: %q body contained no tool calls", conv.Name)
	}
	if err != nil {
		if alreadyStarted {
			p.textSeq++
		}
		return []Event{{
			Type: ParserEventToolCallError,
			Text: conv.Start + body + conv.End,
			Err:  err.Error(),
			ToolCall: ToolCall{
				Index:      startSeq,
				ID:         startID,
				Name:       startName,
				Convention: conv.Name,
				Source:     SourceText,
			},
		}}
	}

	events := make([]Event, 0, len(calls)*2)
	for i, c := range calls {
		id := c.ID
		if i == 0 && alreadyStarted && startID != "" {
			id = startID
		}
		tc := ToolCall{
			Index:      p.textSeq,
			ID:         id,
			Name:       c.Name,
			Arguments:  c.Arguments,
			Source:     SourceText,
			Convention: conv.Name,
		}
		p.textSeq++
		if i > 0 || !alreadyStarted {
			events = append(events, Event{Type: ParserEventToolCallStart, ToolCall: tc})
		}
		events = append(events, Event{Type: ParserEventToolCall, ToolCall: tc})
	}
	return events
}

func (p *Parser) allocNativeIndex(wireIdx int64) int {
	idx := int(wireIdx)
	if idx >= 0 && !p.usedNative[idx] {
		p.usedNative[idx] = true
		if idx >= p.nextNative {
			p.nextNative = idx + 1
		}
		return idx
	}
	for p.usedNative[p.nextNative] {
		p.nextNative++
	}
	idx = p.nextNative
	p.usedNative[idx] = true
	p.nextNative++
	return idx
}

func (p *Parser) assignNativeCallID(c *nativeCall, rawID string) {
	if rawID == "" {
		return
	}
	if owner, seen := p.nativeIDOwners[rawID]; seen && owner != c.index {
		if c.id == "" {
			disambiguated := fmt.Sprintf("%s_%d", rawID, c.index)
			for {
				if _, taken := p.nativeIDOwners[disambiguated]; !taken {
					break
				}
				disambiguated += "_"
			}
			p.nativeIDOwners[disambiguated] = c.index
			c.id = disambiguated
		}
		return
	}
	p.nativeIDOwners[rawID] = c.index
	if c.id == "" || c.id == rawID {
		c.id = rawID
	}
}

func (p *Parser) feedNativeToolCall(d ToolCallDeltaRaw) []Event {
	var events []Event

	c, ok := p.nativeByIdx[d.Index]
	if ok && c.started {
		newCall := false
		if d.ID != "" && c.id != "" && d.ID != c.id {
			owner, seen := p.nativeIDOwners[d.ID]
			if !seen || owner != c.index {
				newCall = true
			}
		} else if d.Name != "" && c.args.Len() > 0 &&
			json.Valid([]byte(strings.TrimSpace(c.args.String()))) {
			newCall = true
		}
		if newCall {
			events = append(events, p.finalizeNativeCall(c)...)
			ok = false
		}
	}
	if !ok {
		c = &nativeCall{index: p.allocNativeIndex(d.Index)}
		p.nativeByIdx[d.Index] = c
		p.nativeOrder = append(p.nativeOrder, c)
	}

	c.started = true
	p.assignNativeCallID(c, d.ID)
	if d.Name != "" {
		if c.name == "" {
			c.name = d.Name
		} else if d.Name != c.name {
			c.name += d.Name
		}
	}

	if !c.overflowed && d.Arguments != "" {
		if c.args.Len()+len(d.Arguments) > p.MaxCaptureBytes {
			c.overflowed = true
			events = append(events, Event{
				Type: ParserEventToolCallError,
				Text: c.args.String(),
				Err: fmt.Sprintf("parser: %q tool call %q arguments exceeded %d bytes",
					nativeConventionName, c.name, p.MaxCaptureBytes),
				ToolCall: ToolCall{
					Index:      c.index,
					ID:         c.id,
					Name:       c.name,
					Source:     SourceNative,
					Convention: nativeConventionName,
				},
			})
			return events
		}
		c.args.WriteString(d.Arguments)
	}
	if c.overflowed {
		return events
	}

	if !c.startEmitted && (c.name != "" || c.args.Len() >= streamToolNameProbeBytes) {
		c.startEmitted = true
		events = append(events, Event{
			Type: ParserEventToolCallStart,
			ToolCall: ToolCall{
				Index:      c.index,
				ID:         c.id,
				Name:       c.name,
				Source:     SourceNative,
				Convention: nativeConventionName,
			},
		})
	}

	if c.startEmitted && c.args.Len() > c.deltaSent {
		fullArgs := c.args.String()
		delta := fullArgs[c.deltaSent:]
		c.deltaSent = len(fullArgs)
		events = append(events, Event{
			Type: ParserEventToolCallDelta,
			ToolCall: ToolCall{
				Index:      c.index,
				ID:         c.id,
				Name:       c.name,
				Arguments:  delta,
				Source:     SourceNative,
				Convention: nativeConventionName,
			},
		})
	}
	return events
}

func (p *Parser) finalizeNativeCall(c *nativeCall) []Event {
	if c == nil || c.done || !c.started {
		return nil
	}
	c.done = true
	if c.overflowed {
		return nil
	}

	var events []Event
	if !c.startEmitted {
		c.startEmitted = true
		events = append(events, Event{
			Type: ParserEventToolCallStart,
			ToolCall: ToolCall{
				Index:      c.index,
				ID:         c.id,
				Name:       c.name,
				Source:     SourceNative,
				Convention: nativeConventionName,
			},
		})
	}

	fullArgs := c.args.String()
	if len(fullArgs) > c.deltaSent {
		delta := fullArgs[c.deltaSent:]
		c.deltaSent = len(fullArgs)
		events = append(events, Event{
			Type: ParserEventToolCallDelta,
			ToolCall: ToolCall{
				Index:      c.index,
				ID:         c.id,
				Name:       c.name,
				Arguments:  delta,
				Source:     SourceNative,
				Convention: nativeConventionName,
			},
		})
	}

	args := strings.TrimSpace(fullArgs)
	if args == "" {
		args = "{}"
	} else if !json.Valid([]byte(args)) {
		if repaired := RepairJSONControlChars(args); json.Valid([]byte(repaired)) {
			args = repaired
		}
	}

	events = append(events, Event{
		Type: ParserEventToolCall,
		ToolCall: ToolCall{
			Index:      c.index,
			ID:         c.id,
			Name:       c.name,
			Arguments:  args,
			Source:     SourceNative,
			Convention: nativeConventionName,
		},
	})
	return events
}

func (p *Parser) finalizeTurn(finishReason string) []Event {
	if finishReason != "" {
		p.finishReason = finishReason
	}
	if p.finished {
		return nil
	}
	p.finished = true

	var events []Event
	for _, c := range p.nativeOrder {
		events = append(events, p.finalizeNativeCall(c)...)
	}
	events = append(events, p.flushIncomplete()...)
	events = append(events, Event{Type: ParserEventDone, FinishReason: p.finishReason})
	return events
}

func (p *Parser) flushActiveCapture() []Event {
	conv := p.activeConv
	rawBody := p.capture.String()

	// If a closing marker appeared earlier in the buffer (e.g. skipped because JSON
	// was malformed/unclosed) and the stream ended with trailing prose after it,
	// isolate the error to the capture block and flush the trailing text cleanly.
	var trailing string
	if conv.End != "" {
		if lastEnd := strings.LastIndex(rawBody, conv.End); lastEnd >= 0 {
			trailing = rawBody[lastEnd+len(conv.End):]
			rawBody = rawBody[:lastEnd]
		}
	}

	if p.finishReason != "length" && conv.End != "" {
		parseInput := strings.TrimSpace(rawBody)
		if conv.Name == "qwen3_xml" {
			parseInput = conv.Start + parseInput
		}
		if calls, err := parseToolCallBody(parseInput); err == nil && len(calls) > 0 {
			var events []Event
			alreadyStarted := p.textStartEmitted
			startID := p.textStartID
			if alreadyStarted && p.textStartName == "" {
				if name, ok := detectStreamingToolName(conv, rawBody); ok {
					p.textStartName = name
				}
			}
			if alreadyStarted && len(rawBody) > p.textDeltaSent {
				events = append(events, Event{
					Type: ParserEventToolCallDelta,
					ToolCall: ToolCall{
						Index:      p.textSeq,
						ID:         startID,
						Name:       p.textStartName,
						Arguments:  rawBody[p.textDeltaSent:],
						Source:     SourceText,
						Convention: conv.Name,
					},
				})
			}
			p.resetCaptureState()
			for i, c := range calls {
				id := c.ID
				if i == 0 && alreadyStarted && startID != "" {
					id = startID
				}
				tc := ToolCall{
					Index:      p.textSeq,
					ID:         id,
					Name:       c.Name,
					Arguments:  c.Arguments,
					Source:     SourceText,
					Convention: conv.Name,
				}
				p.textSeq++
				if i > 0 || !alreadyStarted {
					events = append(events, Event{Type: ParserEventToolCallStart, ToolCall: tc})
				}
				events = append(events, Event{Type: ParserEventToolCall, ToolCall: tc})
			}
			if trailing != "" {
				events = p.emitFlushedText(events, trailing)
			}
			return events
		}
	}

	started := p.textStartEmitted
	seq := p.textSeq
	id := p.textStartID
	name := p.textStartName
	p.resetCaptureState()
	if started {
		p.textSeq++
	}
	errText := conv.Start + rawBody
	if trailing != "" {
		errText += conv.End
	}
	events := []Event{{
		Type: ParserEventToolCallError,
		Text: errText,
		Err:  fmt.Sprintf("parser: stream ended mid %q tool call", conv.Name),
		ToolCall: ToolCall{
			Index:      seq,
			ID:         id,
			Name:       name,
			Convention: conv.Name,
			Source:     SourceText,
		},
	}}
	if trailing != "" {
		events = p.emitFlushedText(events, trailing)
	}
	return events
}

func (p *Parser) flushIncomplete() []Event {
	var events []Event
	switch p.state {
	case stateCapturing:
		events = append(events, p.flushActiveCapture()...)
	case stateThinking:
		if p.pending != "" {
			events = append(events, Event{Type: ParserEventReasoning, Text: p.pending})
			p.pending = ""
		}
		p.thinkEnd = ""
		p.state = stateScanning
	}
	if p.pending != "" {
		events = p.emitFlushedText(events, p.pending)
		p.pending = ""
	}
	return events
}

type rawCall struct {
	ID        string
	Name      string
	Arguments string
}

func parseToolCallBody(body string) ([]rawCall, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, nil
	}

	calls, err := unmarshalToolJSON(body)
	if err == nil {
		return calls, nil
	}

	if stripped := stripCodeFence(body); stripped != body {
		if calls, sErr := unmarshalToolJSON(stripped); sErr == nil {
			return calls, nil
		}
		if repaired := RepairJSONControlChars(stripped); repaired != stripped {
			if calls, rErr := unmarshalToolJSON(repaired); rErr == nil {
				return calls, nil
			}
		}
	}
	if repaired := RepairJSONControlChars(body); repaired != body {
		if calls, rErr := unmarshalToolJSON(repaired); rErr == nil {
			return calls, nil
		}
	}
	if strings.Contains(body, "<tool_call>") {
		if splitCalls, sErr := parseSplitToolCallSegments(body); sErr == nil && len(splitCalls) > 0 {
			return splitCalls, nil
		}
	}
	if strings.Contains(body, "<function=") {
		if calls, xErr := parseXMLToolCalls(body); xErr == nil {
			return calls, nil
		}
	}
	if strings.Contains(body, "<arg_key>") {
		if calls, gErr := parseGLMXMLToolCalls(body); gErr == nil {
			return calls, nil
		}
	}
	if calls, mErr := parseMistralNamedCall(body); mErr == nil {
		return calls, nil
	}
	return nil, err
}

func parseSplitToolCallSegments(body string) ([]rawCall, error) {
	parts := strings.Split(body, "<tool_call>")
	var all []rawCall
	for _, part := range parts {
		part = strings.TrimSpace(strings.ReplaceAll(part, "</tool_call>", ""))
		if part == "" {
			continue
		}
		calls, err := parseToolCallBody(part)
		if err != nil {
			return nil, err
		}
		all = append(all, calls...)
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("parser: no tool calls found")
	}
	return all, nil
}

func unmarshalToolJSON(body string) ([]rawCall, error) {
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()

	var calls []rawCall
	sawValue := false
	for {
		var obj any
		if err := dec.Decode(&obj); err != nil {
			if errors.Is(err, io.EOF) && sawValue {
				return calls, nil
			}
			return nil, err
		}
		sawValue = true
		extracted, err := extractRawCalls(obj)
		if err != nil {
			return nil, err
		}
		calls = append(calls, extracted...)
	}
}

func extractRawCalls(generic any) ([]rawCall, error) {
	switch v := generic.(type) {
	case []any:
		calls := make([]rawCall, 0, len(v))
		for _, item := range v {
			c, err := rawCallFromValue(item)
			if err != nil {
				return nil, err
			}
			calls = append(calls, c)
		}
		return calls, nil
	case map[string]any:
		c, err := rawCallFromValue(v)
		if err != nil {
			return nil, err
		}
		return []rawCall{c}, nil
	default:
		return nil, fmt.Errorf("parser: tool call body is a %T, want object or array", v)
	}
}

func rawCallFromValue(v any) (rawCall, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return rawCall{}, fmt.Errorf("parser: tool call entry is a %T, want object", v)
	}
	id, _ := m["id"].(string)
	if fn, ok := m["function"].(map[string]any); ok {
		if _, hasName := m["name"]; !hasName {
			m = fn
		}
	}

	name, _ := m["name"].(string)
	if name == "" {
		name, _ = m["tool"].(string)
	}
	if name == "" {
		name, _ = m["tool_name"].(string)
	}
	if name == "" {
		return rawCall{}, fmt.Errorf(`parser: tool call entry missing "name"`)
	}

	argsVal, ok := m["arguments"]
	if !ok {
		argsVal, ok = m["parameters"]
	}
	if !ok {
		argsVal, ok = m["input"]
	}
	if !ok {
		argsVal = m["args"]
	}
	switch a := argsVal.(type) {
	case nil:
		return rawCall{ID: id, Name: name, Arguments: "{}"}, nil
	case string:
		trimmed := strings.TrimSpace(a)
		if trimmed == "" {
			trimmed = "{}"
		} else if !json.Valid([]byte(trimmed)) {
			if repaired := RepairJSONControlChars(trimmed); json.Valid([]byte(repaired)) {
				trimmed = repaired
			}
		}
		return rawCall{ID: id, Name: name, Arguments: trimmed}, nil
	default:
		b, err := json.Marshal(a)
		if err != nil {
			return rawCall{}, err
		}
		return rawCall{ID: id, Name: name, Arguments: string(b)}, nil
	}
}

func stripCodeFence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	nl := strings.IndexByte(s, '\n')
	if nl < 0 {
		return s
	}
	rest := strings.TrimSpace(s[nl+1:])
	return strings.TrimSpace(strings.TrimSuffix(rest, "```"))
}

func RepairJSONControlChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inStr := false
	escape := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inStr {
			if c == '"' {
				inStr = true
			}
			b.WriteByte(c)
			continue
		}
		if escape {
			escape = false
			b.WriteByte(c)
			continue
		}
		switch c {
		case '\\':
			escape = true
			b.WriteByte(c)
		case '"':
			inStr = false
			b.WriteByte(c)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	return b.String()
}

func parseXMLToolCalls(body string) ([]rawCall, error) {
	var calls []rawCall
	pos := 0
	for {
		fnRel := strings.Index(body[pos:], "<function=")
		if fnRel < 0 {
			break
		}
		fnStart := pos + fnRel + len("<function=")
		gtRel := strings.IndexByte(body[fnStart:], '>')
		if gtRel < 0 {
			return nil, fmt.Errorf("parser: malformed xml tool call missing '>'")
		}
		fnName := trimToolIdentQuotes(strings.TrimSpace(body[fnStart : fnStart+gtRel]))
		if fnName == "" {
			return nil, fmt.Errorf("parser: xml tool call missing function name")
		}
		innerStart := fnStart + gtRel + 1
		fnEndRel := strings.Index(body[innerStart:], "</function>")
		var inner string
		if fnEndRel >= 0 {
			inner = body[innerStart : innerStart+fnEndRel]
			pos = innerStart + fnEndRel + len("</function>")
		} else {
			inner = body[innerStart:]
			pos = len(body)
		}

		params := make(map[string]string)
		pPos := 0
		for {
			pRel := strings.Index(inner[pPos:], "<parameter=")
			if pRel < 0 {
				break
			}
			keyStart := pPos + pRel + len("<parameter=")
			pGtRel := strings.IndexByte(inner[keyStart:], '>')
			if pGtRel < 0 {
				return nil, fmt.Errorf("parser: malformed xml parameter tag")
			}
			key := trimToolIdentQuotes(strings.TrimSpace(inner[keyStart : keyStart+pGtRel]))
			valStart := keyStart + pGtRel + 1
			endRel := strings.Index(inner[valStart:], "</parameter>")
			if endRel < 0 {
				return nil, fmt.Errorf("parser: unclosed xml parameter %q", key)
			}
			rawVal := inner[valStart : valStart+endRel]
			pPos = valStart + endRel + len("</parameter>")
			if key != "" {
				params[key] = trimSingleOuterNewlines(rawVal)
			}
		}
		if fnEndRel < 0 && len(params) == 0 {
			return nil, fmt.Errorf("parser: unclosed xml function %q", fnName)
		}

		argsJSON := "{}"
		if len(params) > 0 {
			b, err := json.Marshal(params)
			if err != nil {
				return nil, err
			}
			argsJSON = string(b)
		}
		calls = append(calls, rawCall{Name: fnName, Arguments: argsJSON})
	}
	if len(calls) == 0 {
		return nil, fmt.Errorf("parser: no xml tool calls found")
	}
	return calls, nil
}

func parseGLMXMLToolCalls(body string) ([]rawCall, error) {
	firstKey := strings.Index(body, "<arg_key>")
	if firstKey <= 0 {
		return nil, fmt.Errorf("parser: malformed glm tool call")
	}
	fnName := strings.TrimSpace(body[:firstKey])
	if !isToolIdent(fnName) {
		return nil, fmt.Errorf("parser: invalid glm tool name %q", fnName)
	}

	params := make(map[string]string)
	pos := firstKey
	for {
		kRel := strings.Index(body[pos:], "<arg_key>")
		if kRel < 0 {
			if strings.TrimSpace(body[pos:]) != "" {
				return nil, fmt.Errorf("parser: trailing content in glm tool call")
			}
			break
		}
		kStart := pos + kRel + len("<arg_key>")
		kEndRel := strings.Index(body[kStart:], "</arg_key>")
		if kEndRel < 0 {
			return nil, fmt.Errorf("parser: unclosed <arg_key> in glm tool call")
		}
		key := strings.TrimSpace(body[kStart : kStart+kEndRel])
		afterKey := kStart + kEndRel + len("</arg_key>")

		vRel := strings.Index(body[afterKey:], "<arg_value>")
		if vRel < 0 || strings.TrimSpace(body[afterKey:afterKey+vRel]) != "" {
			return nil, fmt.Errorf("parser: missing <arg_value> for key %q", key)
		}
		vStart := afterKey + vRel + len("<arg_value>")
		vEndRel := strings.Index(body[vStart:], "</arg_value>")
		if vEndRel < 0 {
			return nil, fmt.Errorf("parser: unclosed <arg_value> for key %q", key)
		}
		val := trimSingleOuterNewlines(body[vStart : vStart+vEndRel])
		if key != "" {
			params[key] = val
		}
		pos = vStart + vEndRel + len("</arg_value>")
	}

	argsJSON := "{}"
	if len(params) > 0 {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		argsJSON = string(b)
	}
	return []rawCall{{Name: fnName, Arguments: argsJSON}}, nil
}

func trimSingleOuterNewlines(s string) string {
	if after, ok := strings.CutPrefix(s, "\r\n"); ok {
		s = after
	} else if after, ok := strings.CutPrefix(s, "\n"); ok {
		s = after
	}
	if before, ok := strings.CutSuffix(s, "\r\n"); ok {
		s = before
	} else if before, ok := strings.CutSuffix(s, "\n"); ok {
		s = before
	}
	return s
}

func trimToolIdentQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func parseMistralNamedCall(body string) ([]rawCall, error) {
	var head, rest string
	if idx := strings.Index(body, "[ARGS]"); idx > 0 {
		head = strings.TrimSpace(body[:idx])
		rest = strings.TrimSpace(body[idx+len("[ARGS]"):])
	} else if idx := strings.IndexByte(body, '{'); idx > 0 {
		head = strings.TrimSpace(body[:idx])
		rest = strings.TrimSpace(body[idx:])
	} else {
		return nil, fmt.Errorf("parser: not a named mistral call")
	}

	name, id := splitMistralHead(head)
	if !isToolIdent(name) {
		return nil, fmt.Errorf("parser: invalid tool name %q", name)
	}
	if rest == "" {
		rest = "{}"
	}
	if !json.Valid([]byte(rest)) {
		repaired := RepairJSONControlChars(rest)
		if !json.Valid([]byte(repaired)) {
			return nil, fmt.Errorf("parser: invalid json arguments for %q", name)
		}
		rest = repaired
	}
	return []rawCall{{ID: id, Name: name, Arguments: rest}}, nil
}

func splitMistralHead(head string) (name, id string) {
	if cidIdx := strings.Index(head, "[CALL_ID]"); cidIdx > 0 {
		return strings.TrimSpace(head[:cidIdx]), strings.TrimSpace(head[cidIdx+len("[CALL_ID]"):])
	}
	return head, ""
}

func extractMistralStreamingID(captured string) string {
	cidIdx := strings.Index(captured, "[CALL_ID]")
	if cidIdx < 0 {
		return ""
	}
	after := captured[cidIdx+len("[CALL_ID]"):]
	if argsIdx := strings.Index(after, "[ARGS]"); argsIdx >= 0 {
		return strings.TrimSpace(after[:argsIdx])
	}
	if braceIdx := strings.IndexByte(after, '{'); braceIdx >= 0 {
		return strings.TrimSpace(after[:braceIdx])
	}
	return ""
}

func isToolIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func detectStreamingToolName(conv *Convention, captured string) (string, bool) {
	if conv.Name == "qwen3_xml" {
		if gt := strings.IndexByte(captured, '>'); gt > 0 {
			name := trimToolIdentQuotes(strings.TrimSpace(captured[:gt]))
			if isToolIdent(name) {
				return name, true
			}
		}
		return "", false
	}

	trimmed := strings.TrimSpace(captured)
	if trimmed == "" {
		return "", false
	}

	if strings.HasPrefix(trimmed, "```") {
		nl := strings.IndexByte(trimmed, '\n')
		if nl < 0 {
			return "", false
		}
		trimmed = strings.TrimSpace(trimmed[nl+1:])
		trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, "```"))
		if trimmed == "" {
			return "", false
		}
	}

	if strings.HasPrefix(trimmed, "<function=") {
		rest := trimmed[len("<function="):]
		if gt := strings.IndexByte(rest, '>'); gt > 0 {
			name := trimToolIdentQuotes(strings.TrimSpace(rest[:gt]))
			if isToolIdent(name) {
				return name, true
			}
		}
		return "", false
	}

	if trimmed[0] == '{' || trimmed[0] == '[' {
		return scanJSONToolName(trimmed)
	}

	if idx := strings.Index(trimmed, "<arg_key>"); idx > 0 {
		name := strings.TrimSpace(trimmed[:idx])
		if isToolIdent(name) {
			return name, true
		}
	}

	if idx := strings.Index(trimmed, "[CALL_ID]"); idx > 0 {
		name := strings.TrimSpace(trimmed[:idx])
		if isToolIdent(name) {
			return name, true
		}
	}
	if idx := strings.Index(trimmed, "[ARGS]"); idx > 0 {
		name := strings.TrimSpace(trimmed[:idx])
		if isToolIdent(name) {
			return name, true
		}
	}
	if idx := strings.IndexByte(trimmed, '{'); idx > 0 {
		name := strings.TrimSpace(trimmed[:idx])
		if isToolIdent(name) {
			return name, true
		}
	}
	return "", false
}

func scanJSONToolName(s string) (string, bool) {
	i := skipWS(s, 0)
	if i >= len(s) {
		return "", false
	}
	if s[i] == '[' {
		i = skipWS(s, i+1)
	}
	if i >= len(s) || s[i] != '{' {
		return "", false
	}
	return scanJSONObjectToolName(s, i)
}

func scanJSONObjectToolName(s string, i int) (string, bool) {
	if i >= len(s) || s[i] != '{' {
		return "", false
	}
	i = skipWS(s, i+1)
	for i < len(s) {
		if s[i] == '}' || s[i] != '"' {
			return "", false
		}
		key, next, ok := readJSONString(s, i)
		if !ok {
			return "", false
		}
		i = skipWS(s, next)
		if i >= len(s) || s[i] != ':' {
			return "", false
		}
		i = skipWS(s, i+1)
		if i >= len(s) {
			return "", false
		}
		if (key == "name" || key == "tool" || key == "tool_name") && s[i] == '"' {
			val, _, ok := readJSONString(s, i)
			if ok && val != "" {
				return val, true
			}
			return "", false
		}
		if key == "function" && s[i] == '{' {
			if val, ok := scanJSONObjectToolName(s, i); ok {
				return val, true
			}
		}
		nextVal, ok := skipJSONValue(s, i)
		if !ok {
			return "", false
		}
		i = skipWS(s, nextVal)
		if i < len(s) && s[i] == ',' {
			i = skipWS(s, i+1)
			continue
		}
		return "", false
	}
	return "", false
}

func skipWS(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func readJSONString(s string, start int) (string, int, bool) {
	if start >= len(s) || s[start] != '"' {
		return "", start, false
	}
	esc := false
	for i := start + 1; i < len(s); i++ {
		if esc {
			esc = false
			continue
		}
		switch s[i] {
		case '\\':
			esc = true
		case '"':
			var out string
			if err := json.Unmarshal([]byte(s[start:i+1]), &out); err != nil {
				return "", i + 1, false
			}
			return out, i + 1, true
		}
	}
	return "", len(s), false
}

func skipJSONValue(s string, i int) (int, bool) {
	i = skipWS(s, i)
	if i >= len(s) {
		return i, false
	}
	switch s[i] {
	case '"':
		_, next, ok := readJSONString(s, i)
		return next, ok
	case '{', '[':
		depth := 0
		inStr := false
		esc := false
		for ; i < len(s); i++ {
			c := s[i]
			if inStr {
				if esc {
					esc = false
				} else if c == '\\' {
					esc = true
				} else if c == '"' {
					inStr = false
				}
				continue
			}
			switch c {
			case '"':
				inStr = true
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
		}
		return len(s), false
	default:
		for i < len(s) {
			switch s[i] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return i, true
			}
			i++
		}
		return len(s), false
	}
}
