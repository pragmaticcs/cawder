//go:build !linux

package tools

import (
	"fmt"
	"runtime"

	"github.com/pragmaticcs/cawder/internal/core/config"
)

func NewCommandSandbox(_ string, cfg config.SandboxConfig) (CmdWrapper, string, error) {
	cfg = cfg.WithDefaults()
	switch cfg.Mode {
	case "off":
		return nil, "", nil
	case "auto":
		return nil, fmt.Sprintf("bubblewrap sandbox unavailable on %s; running commands host-direct", runtime.GOOS), nil
	default:
		return nil, "", fmt.Errorf(
			"sandbox.mode=%q requires bubblewrap (Linux only); set sandbox.mode = \"auto\" or \"off\" in config.toml",
			cfg.Mode,
		)
	}
}
