package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/charmbracelet/bubbles/help"
	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/pragmaticcs/cawder/internal/core"
	"github.com/pragmaticcs/cawder/internal/core/config"
	"github.com/pragmaticcs/cawder/internal/core/memory"
	"github.com/pragmaticcs/cawder/internal/ui/components/chat"
	"github.com/pragmaticcs/cawder/internal/ui/components/input"
	"github.com/pragmaticcs/cawder/internal/ui/components/picker"
	"github.com/pragmaticcs/cawder/internal/ui/styles"
)

type TUIMode int

const (
	TUIModeChat TUIMode = iota
	TUIModeSessionSelect
	TUIModeModelSelect
)

type Model struct {
	// Agent
	agent         *core.AgentLoop
	agentCh       <-chan core.AgentEvent
	cancel        context.CancelFunc
	runID         uint64
	config        config.AgentConfig
	selectedModel config.AgentModel

	// Session
	sessions *memory.SessionManager

	// Visual components
	chat          chat.Model
	input         input.Model
	spinner       spinner.Model
	help          help.Model
	modelPicker   picker.Model[config.AgentModel]
	sessionPicker picker.Model[SessionItem]

	// State
	mode          TUIMode
	responding    bool
	startTime     time.Time
	elapsed       time.Duration
	tokenCount    int
	statusMsg     string
	needTokenSync bool

	// Dimensions
	width  int
	height int

	// Directory
	cwd string
}

func New(c config.AgentConfig, s *memory.SessionManager) (Model, error) {
	sp := spinner.New(
		spinner.WithSpinner(spinner.Dot),
		spinner.WithStyle(styles.StatusStyle),
	)

	h := help.New()
	h.Styles = styles.ListHelpStyles

	if len(c.Selected) == 0 {
		return Model{}, errors.New("select a model before launching cawder")
	}
	selectedModel, ok := c.Models[c.Selected]
	if !ok {
		return Model{}, fmt.Errorf("selected model (%s) is not declared", c.Selected)
	}
	cwd, _ := os.Getwd()
	if real, err := filepath.EvalSymlinks(cwd); err == nil && real != "" {
		cwd = real
	}

	return Model{
		sessions:      s,
		config:        c,
		selectedModel: selectedModel,
		chat:          chat.New(),
		input:         input.New("Build me a startup. Do not hallucinate. Do not make mistakes."),
		spinner:       sp,
		help:          h,
		mode:          TUIModeChat,
		cwd:           cwd,
	}, nil
}

func (m Model) Init() tea.Cmd {
	return m.input.Init()
}

func (m Model) innerSize() (int, int) {
	w := max(m.width-styles.AppStyle.GetHorizontalFrameSize(), 0)
	h := max(m.height-styles.AppStyle.GetVerticalFrameSize(), 0)
	return w, h
}

func (m Model) recalcLayout() Model {
	if m.width <= 0 || m.height <= 0 {
		return m
	}
	innerW, innerH := m.innerSize()

	m.help.Width = innerW
	m.input.SetWidth(max(innerW-styles.InputStyle.GetHorizontalFrameSize(), 1))

	chromeH := lipgloss.Height(m.headerView(innerW)) +
		lipgloss.Height(m.inputView(innerW)) +
		lipgloss.Height(m.footerView(innerW))
	chatH := max(innerH-chromeH, 1)

	m.chat.SetSize(innerW, chatH)
	m.modelPicker.SetSize(innerW, innerH)
	m.sessionPicker.SetSize(innerW, innerH)
	return m
}
