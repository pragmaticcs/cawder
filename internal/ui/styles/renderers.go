package styles

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/lipgloss"
)

//go:embed gruvbox.json
var gruvboxJSON []byte

var baseStyleOnce = sync.OnceValues(func() (ansi.StyleConfig, error) {
	var style ansi.StyleConfig
	if err := json.Unmarshal(gruvboxJSON, &style); err != nil {
		return ansi.StyleConfig{}, err
	}
	zero := uint(0)
	style.Document.Margin = &zero
	return style, nil
})

func adaptiveHex(c lipgloss.AdaptiveColor) string {
	if lipgloss.HasDarkBackground() {
		return c.Dark
	}
	return c.Light
}

func tint(style ansi.StyleConfig, hex string) ansi.StyleConfig {
	c := hex
	style.Document.Color = &c
	style.Paragraph.Color = &c
	style.Text.Color = &c
	style.Item.Color = &c
	return style
}

type Renderers struct {
	User      *glamour.TermRenderer
	Agent     *glamour.TermRenderer
	Reasoning *glamour.TermRenderer
}

func newTintedRenderer(hex string, width int) (*glamour.TermRenderer, error) {
	base, err := baseStyleOnce()
	if err != nil {
		return nil, fmt.Errorf("load base style: %w", err)
	}
	return glamour.NewTermRenderer(
		glamour.WithStyles(tint(base, hex)),
		glamour.WithWordWrap(max(width, 20)),
	)
}

func NewRenderers(width int) Renderers {
	user, _ := newTintedRenderer(adaptiveHex(gruvBlue), width)
	agent, _ := newTintedRenderer(adaptiveHex(gruvFg), width)
	reasoning, _ := newTintedRenderer(adaptiveHex(gruvGray), width-2)
	return Renderers{
		User:      user,
		Agent:     agent,
		Reasoning: reasoning,
	}
}