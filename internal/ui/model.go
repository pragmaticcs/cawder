package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/help"
	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/pragmaticcs/cawder/internal/core"
	"github.com/pragmaticcs/cawder/internal/core/config"
	mcpclient "github.com/pragmaticcs/cawder/internal/core/mcp"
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
	TUIModeMCPList
	TUIModeConfirm
)

type Model struct {
	// Agent
	agent         *core.AgentLoop
	agentCh       <-chan core.AgentEvent
	cancel        context.CancelFunc
	runID         uint64
	config        config.AgentConfig
	selectedModel config.AgentModel

	// MCP
	mcp          *mcpclient.Manager
	bridge       *approvalBridge
	confirm      *confirmState
	confirmQueue []approvalRequest
	mcpSummary   string
	mcpPicker    picker.Model[mcpclient.ServerStatus]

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

	bridge := newApprovalBridge()
	mcpMgr := mcpclient.NewManager(cwd, c.MCP)
	mcpMgr.SetApprover(bridge.Approve)

	mode := TUIModeChat
	var initialConfirm *confirmState
	if len(c.UntrustedMCPServers) > 0 {
		mode = TUIModeConfirm
		initialConfirm = newProjectMCPConfirm(c.UntrustedMCPServers, c.RawProjectMCP)
	}

	var initialStatus string
	if len(c.IgnoredProjectFields) > 0 {
		initialStatus = fmt.Sprintf(
			"ignored repo config [%s]; configure in global config",
			strings.Join(c.IgnoredProjectFields, ", "),
		)
	}

	return Model{
		sessions:      s,
		config:        c,
		selectedModel: selectedModel,
		mcp:           mcpMgr,
		bridge:        bridge,
		confirm:       initialConfirm,
		mcpSummary:    summarizeMCPStatuses(mcpMgr.Statuses()),
		statusMsg:     initialStatus,
		chat:          chat.New(),
		input:         input.New("Build me a startup. Do not hallucinate. Do not make mistakes."),
		spinner:       sp,
		help:          h,
		mode:          mode,
		cwd:           cwd,
	}, nil
}

func (m Model) Init() tea.Cmd {
	return tea.Batch(
		m.input.Init(),
		startAndAwaitMCP(m.mcp, m.bridge),
		listenForMCPApprovals(m.bridge),
	)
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

	bottomH := lipgloss.Height(m.inputView(innerW))
	if m.mode == TUIModeConfirm {
		bottomH = lipgloss.Height(m.confirmView(innerW))
	}
	chromeH := lipgloss.Height(m.headerView(innerW)) +
		bottomH +
		lipgloss.Height(m.footerView(innerW))
	chatH := max(innerH-chromeH, 1)

	m.chat.SetSize(innerW, chatH)
	m.modelPicker.SetSize(innerW, innerH)
	m.sessionPicker.SetSize(innerW, innerH)
	m.mcpPicker.SetSize(innerW, innerH)
	return m
}
