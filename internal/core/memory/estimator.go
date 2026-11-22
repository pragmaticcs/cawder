package memory

import "sync"

type TokenEstimator struct {
	charsPerToken float64
	mu            sync.RWMutex
}

func NewTokenEstimator() *TokenEstimator {
	return &TokenEstimator{
		charsPerToken: 3.0,
	}
}

func (e *TokenEstimator) Estimate(bytes int) int {
	if bytes <= 0 {
		return 0
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return int(float64(bytes) / e.charsPerToken)
}

func (e *TokenEstimator) EstimateMessage(msg Message) int {
	return e.Estimate(msg.CharCount())
}

func (e *TokenEstimator) EstimateMessages(msgs []Message) int {
	total := 0
	for _, msg := range msgs {
		total += e.EstimateMessage(msg)
	}
	return total
}

func (e *TokenEstimator) EstimateString(s string) int {
	if s == "" {
		return 0
	}
	return max(1, e.Estimate(len(s)))
}

func (e *TokenEstimator) Update(bytes int, promptTokens int) {
	if promptTokens <= 0 || bytes <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	currentRatio := float64(bytes) / float64(promptTokens)
	emaRatio := (e.charsPerToken * 0.8) + (currentRatio * 0.2)
	e.charsPerToken = min(max(emaRatio, 1.2), 8.0)
}

func (e *TokenEstimator) Tighten(factor float64) {
	if factor <= 0 || factor >= 1 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.charsPerToken = max(e.charsPerToken*factor, 1.2)
}
