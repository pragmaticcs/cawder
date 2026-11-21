package input

import (
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type InputMode int

const (
	InputText InputMode = iota
	InputTerminal
)

type Model struct {
	input textinput.Model
	mode  InputMode
}

func New(placeholder string) Model {
	ti := textinput.New()
	ti.Placeholder = placeholder
	ti.CharLimit = 4096
	ti.Focus()
	return Model{
		input: ti,
		mode:  InputText,
	}
}

func (m Model) Value() string {
	return m.input.Value()
}

func (m *Model) SetWidth(w int) {
	promptW := lipgloss.Width(m.input.Prompt)
	m.input.Width = max(w-promptW-1, 1)
}

func (m *Model) Focus() tea.Cmd {
	return m.input.Focus()
}