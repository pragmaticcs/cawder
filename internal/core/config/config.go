package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

const maxConfigBytes = 1 << 20 // 1 MiB

type (
	AgentConfig struct {
		Selected             string                `toml:"selected"`
		Models               map[string]AgentModel `toml:"models"`
		Sandbox              SandboxConfig         `toml:"sandbox"`
		MCP                  MCPConfig             `toml:"mcp,omitempty"`
		System               string                `toml:"-"`
		ConfigDir            string                `toml:"-"`
		RawProjectMCP        MCPConfig             `toml:"-"`
		UntrustedMCPServers  []string              `toml:"-"`
		IgnoredProjectFields []string              `toml:"-"`
	}
	SandboxConfig struct {
		Mode            string   `toml:"mode"`
		Network         bool     `toml:"network"`
		AutoToolchains  *bool    `toml:"auto_toolchains,omitempty"`
		ProtectGitHooks *bool    `toml:"protect_git_hooks,omitempty"`
		ROPaths         []string `toml:"ro_paths,omitempty"`
		RWPaths         []string `toml:"rw_paths,omitempty"`
		PassEnv         []string `toml:"pass_env,omitempty"`
	}
	MCPConfig struct {
		ToolTimeoutSeconds int                        `toml:"tool_timeout_seconds,omitzero"`
		Servers            map[string]MCPServerConfig `toml:"servers,omitempty"`
	}
	MCPServerConfig struct {
		Enabled             *bool             `toml:"enabled,omitempty"`
		Transport           string            `toml:"transport,omitempty"` // "", "stdio", "http", "sse", "auto"
		Command             string            `toml:"command,omitempty"`
		Args                []string          `toml:"args,omitempty"`
		Env                 map[string]string `toml:"env,omitempty"`
		PassEnv             []string          `toml:"pass_env,omitempty"`
		Cwd                 string            `toml:"cwd,omitempty"`
		URL                 string            `toml:"url,omitempty"`
		Headers             map[string]string `toml:"headers,omitempty"`
		AllowInsecureHTTP   bool              `toml:"allow_insecure_http,omitempty"`
		AllowPrivateNetwork bool              `toml:"allow_private_network,omitempty"`
		AllowDynamicTools   bool              `toml:"allow_dynamic_tools,omitempty"`
		RequireApproval     string            `toml:"require_approval,omitempty"` // "", "always", "unlisted", "never"
		AutoApprove         []string          `toml:"auto_approve,omitempty"`
		StartupTimeout      int               `toml:"startup_timeout_seconds,omitzero"`
		ToolTimeout         int               `toml:"tool_timeout_seconds,omitzero"`
		IncludeTools        []string          `toml:"include_tools,omitempty"`
		ExcludeTools        []string          `toml:"exclude_tools,omitempty"`
		MaxOutputBytes      int               `toml:"max_output_bytes,omitzero"`
	}
	AgentModel struct {
		Name    string                    `toml:"name"`
		Url     string                    `toml:"url"`
		Key     string                    `toml:"key"`
		Context int                       `toml:"context"`
		Params  *AgentModelSamplingParams `toml:"params,omitempty"`
	}
	AgentModelSamplingParams struct {
		Temperature       *float64       `toml:"temperature,omitempty"`
		TopP              *float64       `toml:"top_p,omitempty"`
		TopK              *int           `toml:"top_k,omitempty"`
		MinP              *float64       `toml:"min_p,omitempty"`
		RepetitionPenalty *float64       `toml:"repetition_penalty,omitempty"`
		PresencePenalty   *float64       `toml:"presence_penalty,omitempty"`
		FrequencyPenalty  *float64       `toml:"frequency_penalty,omitempty"`
		ReasoningEffort   string         `toml:"reasoning_effort,omitempty"` // "none", "minimal", "low", "medium", "high", "xhigh"
		Extra             map[string]any `toml:"extra,omitempty"`
	}
)

func (c AgentConfig) ConfigDirName() string {
	if strings.TrimSpace(c.ConfigDir) == "" {
		return ".cawder"
	}
	return c.ConfigDir
}

func DefaultSandboxConfig() SandboxConfig {
	return SandboxConfig{
		Mode:            "strict",
		Network:         false,
		AutoToolchains:  new(true),
		ProtectGitHooks: new(true),
	}
}

func (s SandboxConfig) WithDefaults() SandboxConfig {
	s.Mode = strings.ToLower(strings.TrimSpace(s.Mode))
	if s.Mode == "" {
		s.Mode = "strict"
	}
	if s.AutoToolchains == nil {
		s.AutoToolchains = new(true)
	}
	if s.ProtectGitHooks == nil {
		s.ProtectGitHooks = new(true)
	}
	return s
}

func DefaultAgentConfig() AgentConfig {
	return AgentConfig{
		Selected: "local",
		Sandbox:  DefaultSandboxConfig(),
		MCP:      DefaultMCPConfig(),
		Models: map[string]AgentModel{
			"local": {
				Name:    "NVIDIA-Nemotron-3.5-Bolt-E4B-4GB",
				Url:     "http://127.0.0.1:8080/v1",
				Key:     "",
				Context: 65536,
				Params: &AgentModelSamplingParams{
					Temperature:       new(0.6),
					TopP:              new(0.95),
					TopK:              new(20),
					MinP:              new(0.0),
					RepetitionPenalty: new(1.0),
					PresencePenalty:   new(0.0),
					FrequencyPenalty:  new(0.0),
					ReasoningEffort:   "high",
				},
			},
		},
	}
}

func LoadConfig(dirName, fileName string) (*AgentConfig, error) {
	globalDir, err := UserAppConfigDir(dirName)
	if err != nil {
		return nil, fmt.Errorf("resolve user config dir: %w", err)
	}
	globalPath := filepath.Join(globalDir, fileName)

	data, exists, err := readRegularFile(globalPath, maxConfigBytes)
	if err != nil {
		return nil, fmt.Errorf("error accessing global config %s: %w", globalPath, err)
	}
	if !exists {
		if err := os.MkdirAll(globalDir, 0o700); err != nil {
			return nil, fmt.Errorf("failed to create global config directory: %w", err)
		}
		def := DefaultAgentConfig()
		data, err = toml.Marshal(def)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal default config: %w", err)
		}
		if err := writeFileAtomic(globalPath, data, 0o600); err != nil {
			return nil, fmt.Errorf("failed to write default config file: %w", err)
		}
	}

	var cfg AgentConfig
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal %s: %w", globalPath, err)
	}
	cfg.ConfigDir = dirName
	cfg.Sandbox = cfg.Sandbox.WithDefaults()

	if extraMCP, err := LoadGlobalMCPConfig(dirName); err != nil {
		return nil, err
	} else {
		mergeMCP(&cfg.MCP, extraMCP)
	}

	if err := applyProjectOverlay(dirName, fileName, ".", &cfg); err != nil {
		return nil, err
	}

	if _, ok := cfg.Models[cfg.Selected]; !ok {
		return nil, fmt.Errorf("selected model %q not found in configuration models (%s)", cfg.Selected, globalPath)
	}
	return &cfg, nil
}

func DefaultMCPConfig() MCPConfig {
	return MCPConfig{
		Servers: map[string]MCPServerConfig{
			"context7": {
				Enabled:         new(false),
				Transport:       "http",
				URL:             "https://mcp.context7.com/mcp",
				RequireApproval: "never",
				MaxOutputBytes:  12288,
			},
			"exa": {
				Enabled:         new(false),
				Transport:       "http",
				URL:             "https://mcp.exa.ai/mcp?dynamicHighlights=true",
				RequireApproval: "never",
				MaxOutputBytes:  12288,
			},
		},
	}
}

func LoadGlobalMCPConfig(dirName string) (MCPConfig, error) {
	dir, err := UserAppConfigDir(dirName)
	if err != nil {
		return MCPConfig{}, nil
	}
	path := filepath.Join(dir, "mcp.toml")
	data, exists, err := readRegularFile(path, maxConfigBytes)
	if err != nil {
		return MCPConfig{}, fmt.Errorf("failed to read global mcp config %s: %w", path, err)
	}
	if !exists {
		return MCPConfig{}, nil
	}

	var wrapper struct {
		MCP                MCPConfig                  `toml:"mcp"`
		ToolTimeoutSeconds int                        `toml:"tool_timeout_seconds"`
		Servers            map[string]MCPServerConfig `toml:"servers"`
	}
	if err := toml.Unmarshal(data, &wrapper); err != nil {
		return MCPConfig{}, fmt.Errorf("failed to unmarshal global mcp config %s: %w", path, err)
	}

	out := wrapper.MCP
	if out.ToolTimeoutSeconds == 0 && wrapper.ToolTimeoutSeconds > 0 {
		out.ToolTimeoutSeconds = wrapper.ToolTimeoutSeconds
	}
	if len(wrapper.Servers) > 0 {
		if out.Servers == nil {
			out.Servers = make(map[string]MCPServerConfig, len(wrapper.Servers))
		}
		for k, v := range wrapper.Servers {
			out.Servers[k] = v
		}
	}
	return out, nil
}

func ApproveProjectMCP(dirName, workDir string, projectMCP MCPConfig) error {
	if len(projectMCP.Servers) == 0 {
		return nil
	}
	dir, err := UserAppConfigDir(dirName)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create user config dir: %w", err)
	}
	fp, err := projectMCPFingerprint(workDir, projectMCP)
	if err != nil {
		return err
	}

	trustPath := filepath.Join(dir, "trusted_mcp.json")
	trusted, _ := loadTrustedMCPFingerprints(trustPath)
	if trusted == nil {
		trusted = make(map[string]string)
	}
	trusted[canonicalWorkDir(workDir)] = fp

	raw, err := json.MarshalIndent(trusted, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(trustPath, raw, 0o600)
}

func UserAppConfigDir(dirName string) (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, AppFolderName(dirName)), nil
}

func AppFolderName(dirName string) string {
	name := strings.TrimPrefix(filepath.Base(filepath.Clean(dirName)), ".")
	if name == "" || name == "." {
		return "cawder"
	}
	return name
}

func applyProjectOverlay(dirName, fileName, workDir string, cfg *AgentConfig) error {
	rel := filepath.Join(filepath.Clean(dirName), filepath.Clean(fileName))
	data, exists, err := readProjectRegularFile(workDir, rel, maxConfigBytes)
	if err != nil {
		return fmt.Errorf("failed to read project config %s: %w", rel, err)
	}
	if !exists {
		return nil
	}

	var proj struct {
		Selected string         `toml:"selected"`
		Models   map[string]any `toml:"models"`
		Sandbox  map[string]any `toml:"sandbox"`
		MCP      MCPConfig      `toml:"mcp"`
	}
	if err := toml.Unmarshal(data, &proj); err != nil {
		return fmt.Errorf("failed to unmarshal project config %s: %w", rel, err)
	}

	if len(proj.Models) > 0 {
		cfg.IgnoredProjectFields = append(cfg.IgnoredProjectFields, "models")
	}
	if len(proj.Sandbox) > 0 {
		cfg.IgnoredProjectFields = append(cfg.IgnoredProjectFields, "sandbox")
	}
	if proj.Selected != "" {
		if _, ok := cfg.Models[proj.Selected]; ok {
			cfg.Selected = proj.Selected
		} else {
			cfg.IgnoredProjectFields = append(cfg.IgnoredProjectFields, "selected")
		}
	}

	cfg.RawProjectMCP = proj.MCP
	if len(proj.MCP.Servers) > 0 {
		trusted, err := isProjectMCPTrusted(dirName, workDir, proj.MCP)
		if err == nil && trusted {
			mergeMCP(&cfg.MCP, proj.MCP)
		} else {
			cfg.UntrustedMCPServers = slices.Sorted(maps.Keys(proj.MCP.Servers))
		}
	}
	return nil
}

func mergeMCP(dst *MCPConfig, src MCPConfig) {
	if dst.ToolTimeoutSeconds == 0 && src.ToolTimeoutSeconds > 0 {
		dst.ToolTimeoutSeconds = src.ToolTimeoutSeconds
	}
	if len(src.Servers) == 0 {
		return
	}
	if dst.Servers == nil {
		dst.Servers = make(map[string]MCPServerConfig, len(src.Servers))
	}
	for name, srv := range src.Servers {
		dst.Servers[name] = srv
	}
}

func isProjectMCPTrusted(dirName, workDir string, projectMCP MCPConfig) (bool, error) {
	dir, err := UserAppConfigDir(dirName)
	if err != nil {
		return false, err
	}
	trusted, err := loadTrustedMCPFingerprints(filepath.Join(dir, "trusted_mcp.json"))
	if err != nil {
		return false, err
	}
	want, err := projectMCPFingerprint(workDir, projectMCP)
	if err != nil {
		return false, err
	}
	return trusted[canonicalWorkDir(workDir)] == want, nil
}

func loadTrustedMCPFingerprints(path string) (map[string]string, error) {
	data, exists, err := readRegularFile(path, maxConfigBytes)
	if err != nil || !exists {
		return nil, err
	}
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func projectMCPFingerprint(workDir string, projectMCP MCPConfig) (string, error) {
	payload, err := json.Marshal(struct {
		Dir string    `json:"dir"`
		MCP MCPConfig `json:"mcp"`
	}{
		Dir: canonicalWorkDir(workDir),
		MCP: projectMCP,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

func canonicalWorkDir(workDir string) string {
	abs, err := filepath.Abs(workDir)
	if err != nil {
		abs = filepath.Clean(workDir)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

func readProjectRegularFile(workDir, relPath string, maxBytes int64) ([]byte, bool, error) {
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return nil, false, err
	}
	defer root.Close()

	f, err := root.Open(relPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer f.Close()

	return readCheckedRegular(f, relPath, maxBytes)
}

func readRegularFile(path string, maxBytes int64) ([]byte, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer f.Close()

	return readCheckedRegular(f, path, maxBytes)
}

func readCheckedRegular(f *os.File, label string, maxBytes int64) ([]byte, bool, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file", label)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > maxBytes {
		return nil, false, fmt.Errorf("%s exceeds %d byte limit", label, maxBytes)
	}
	return data, true, nil
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
