package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/pragmaticcs/cawder/internal/ui/keys"
	"github.com/pragmaticcs/cawder/internal/ui/styles"
)

func (m Model) View() string {
	if m.width <= 0 || m.height <= 0 {
		return ""
	}
	innerW, _ := m.innerSize()

	var content string
	switch m.mode {
	case TUIModeChat:
		content = lipgloss.JoinVertical(
			lipgloss.Left,
			m.headerView(innerW),
			m.chat.View(),
			m.inputView(innerW),
			m.footerView(innerW),
		)
	case TUIModeConfirm:
		content = lipgloss.JoinVertical(
			lipgloss.Left,
			m.headerView(innerW),
			m.chat.View(),
			m.confirmView(innerW),
			m.footerView(innerW),
		)
	case TUIModeModelSelect:
		content = m.modelPicker.View()
	case TUIModeSessionSelect:
		content = m.sessionPicker.View()
	case TUIModeMCPList:
		content = m.mcpPicker.View()
	}

	return styles.AppStyle.Render(content)
}

func getGreeting() string {
	hour := time.Now().Hour()

	switch {
	case hour < 12:
		return "Good morning!"
	case hour < 18:
		return "Good afternoon!"
	default:
		return "Good evening!"
	}
}

func (m Model) headerView(innerW int) string {
	var badge string
	if m.responding {
		badge = styles.HeaderStyle.MarginBottom(0).Render("Cawder is working...")
	} else {
		badge = styles.HeaderStyle.MarginBottom(0).Render(
			fmt.Sprintf("Cawder says '%s'", getGreeting()),
		)
	}

	topRow := badge
	if path := shortenHome(sanitizeUI(m.cwd, false)); path != "" {
		avail := innerW - lipgloss.Width(badge) - 2
		if avail >= 4 {
			right := styleHeaderPath(truncateLeftRunes(path, avail))
			gap := max(innerW-lipgloss.Width(badge)-lipgloss.Width(right), 2)
			topRow = badge + strings.Repeat(" ", gap) + right
		}
	}

	rule := lipgloss.NewStyle().
		Foreground(styles.ColorMuted).
		Faint(true).
		MarginBottom(1).
		Render(strings.Repeat("─", max(innerW, 1)))

	return lipgloss.JoinVertical(lipgloss.Left, topRow, rule)
}

func styleHeaderPath(path string) string {
	parentStyle := lipgloss.NewStyle().Foreground(styles.ColorMuted)
	leafStyle := lipgloss.NewStyle().Foreground(styles.ColorTool).Bold(true)

	parent, leaf := filepath.Split(path)
	if leaf == "" {
		return parentStyle.Render(parent)
	}
	return parentStyle.Render(parent) + leafStyle.Render(leaf)
}

func (m Model) inputView(innerW int) string {
	boxW := max(innerW-styles.InputStyle.GetHorizontalBorderSize(), 0)
	return styles.InputStyle.Width(boxW).Render(m.input.View())
}

func (m Model) footerView(innerW int) string {
	helpView := m.help.View(keys.Keys)

	limit := m.selectedModel.Context
	limitStr := formatContextLimit(limit)
	pct := 0.0
	if limit > 0 {
		pct = (float64(m.tokenCount) / float64(limit)) * 100
	}

	statusModel := fmt.Sprintf("model: %s", sanitizeUI(m.selectedModel.Name, false))
	statusContext := fmt.Sprintf("ctx: %d/%s (%.0f%%)", m.tokenCount, limitStr, pct)
	statusText := fmt.Sprintf("%s  •  %s", statusModel, statusContext)
	if m.mcpSummary != "" {
		statusText = fmt.Sprintf("%s  •  %s", statusText, sanitizeUI(m.mcpSummary, false))
	}

	safeStatusMsg := sanitizeUI(m.statusMsg, false)
	var statusLine string
	if m.responding {
		label := "generating..."
		if safeStatusMsg != "" {
			label = safeStatusMsg
		}
		timeStr := fmt.Sprintf("%.1fs", m.elapsed.Seconds())
		statusText = fmt.Sprintf("%s (%s)  •  %s", label, timeStr, statusText)
		spinnerView := m.spinner.View() + " "
		statusText = truncateRunes(statusText, max(innerW-lipgloss.Width(spinnerView), 1))
		statusLine = spinnerView + styles.StatusStyle.Render(statusText)
	} else {
		if safeStatusMsg != "" {
			statusText = fmt.Sprintf("%s  •  %s", statusText, safeStatusMsg)
		}
		statusText = truncateRunes(statusText, max(innerW, 1))
		statusLine = styles.StatusStyle.Render(statusText)
	}

	footer := lipgloss.JoinVertical(lipgloss.Left, statusLine, helpView)
	return styles.FooterStyle.Render(footer)
}

func truncateRunes(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxCols {
		return s
	}
	if maxCols == 1 {
		return "…"
	}
	return string(r[:maxCols-1]) + "…"
}

func truncateLeftRunes(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxCols {
		return s
	}
	if maxCols == 1 {
		return "…"
	}
	return "…" + string(r[len(r)-(maxCols-1):])
}

func formatContextLimit(limit int) string {
	if limit >= 1000 {
		if limit%1000 == 0 {
			return fmt.Sprintf("%dk", limit/1000)
		}
		return fmt.Sprintf("%.1fk", float64(limit)/1000.0)
	}
	return fmt.Sprintf("%d", limit)
}

func shortenHome(path string) string {
	if path == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(path, home+string(filepath.Separator)); ok {
		return "~" + string(filepath.Separator) + rest
	}
	return path
}
