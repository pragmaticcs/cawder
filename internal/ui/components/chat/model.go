package chat

import (
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/pragmaticcs/cawder/internal/ui/components/message"
	"github.com/pragmaticcs/cawder/internal/ui/styles"
)

type Model struct {
	viewport  viewport.Model
	messages  []message.Model
	streaming *message.Model
	ready     bool

	width  int
	height int

	toolIndex map[string]int

	renderers styles.Renderers
}

func New() Model {
	return Model{
		messages:  []message.Model{},
		toolIndex: make(map[string]int),
	}
}

func (m Model) Init() tea.Cmd {
	return nil
}

func newViewportKeyMap() viewport.KeyMap {
	km := viewport.DefaultKeyMap()
	km.Down.SetKeys("down")
	km.Up.SetKeys("up")
	km.HalfPageDown.SetKeys("ctrl+d")
	km.HalfPageUp.SetKeys("ctrl+u")
	km.PageDown.SetKeys("pgdown")
	km.PageUp.SetKeys("pgup")
	return km
}

func (m *Model) SetSize(width, height int) {
	width = max(width, 0)
	height = max(height, 0)
	if m.ready && m.width == width && m.height == height {
		return
	}

	wasAtBottom := !m.ready || m.viewport.AtBottom()
	widthChanged := !m.ready || m.width != width
	m.width = width
	m.height = height

	if !m.ready {
		m.viewport = viewport.New(width, height)
		m.viewport.KeyMap = newViewportKeyMap()
		m.ready = true
	} else {
		m.viewport.Width = width
		m.viewport.Height = height
	}

	if widthChanged {
		m.renderers = styles.NewRenderers(width)
	}
	m.sync(wasAtBottom)
}
