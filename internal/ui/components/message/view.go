package message

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/lipgloss"
	"github.com/pragmaticcs/cawder/internal/ui/styles"
)

func (m *Model) View(renderers styles.Renderers, width int) string {
	if m.rendered != "" && m.renderedWidth == width {
		return m.rendered
	}

	var out string
	switch m.Type {
	case MessageUserResponse:
		out = styles.UserResponseStyle.Render(renderMarkdown(renderers.User, m.Content))
	case MessageAgentResponse:
		out = styles.AgentResponseStyle.Render(renderMarkdown(renderers.Agent, m.Content))
	case MessageAgentReasoning:
		out = styles.AgentReasoningStyle.Render(renderMarkdown(renderers.Reasoning, m.Content))
	case MessageToolCall:
		out = m.Tool.View(width)
	case MessageError:
		text := fmt.Sprintf("Error: %s", m.Content)
		w := max(width-styles.ErrorStyle.GetHorizontalBorderSize(), 1)
		out = styles.ErrorStyle.Width(w).Render(text)
	default:
		out = lipgloss.NewStyle().Render("loading...")
	}

	m.rendered = out
	m.renderedWidth = width
	return out
}

func renderMarkdown(r *glamour.TermRenderer, content string) string {
	if r == nil {
		return strings.Trim(content, "\n")
	}
	rendered, err := r.Render(content)
	if err != nil {
		return strings.Trim(content, "\n")
	}
	return strings.Trim(rendered, "\n")
}
