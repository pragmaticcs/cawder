package ui

import (
	"context"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/pragmaticcs/cawder/internal/core"
)

type agentMsg struct {
	runID uint64
	event core.AgentEvent
}

type agentClosedMsg struct {
	runID uint64
}

func invokeAgent(ctx context.Context, runID uint64, agent *core.AgentLoop, prompt string) tea.Cmd {
	return func() tea.Msg {
		ch, err := agent.Run(ctx, prompt)
		if err != nil {
			return agentMsg{
				runID: runID,
				event: core.AgentEventError{Error: err},
			}
		}
		return agentMsg{
			runID: runID,
			event: core.AgentEventInvoke{Ch: ch},
		}
	}
}

func listenForAgent(runID uint64, ch <-chan core.AgentEvent) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		event, ok := <-ch
		if !ok {
			return agentClosedMsg{runID: runID}
		}
		return agentMsg{
			runID: runID,
			event: event,
		}
	}
}
