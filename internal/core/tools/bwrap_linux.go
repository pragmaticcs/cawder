//go:build linux

package tools

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/pragmaticcs/cawder/internal/core/config"
)

const (
	sandboxHome     = "/home/sandbox"
	tmpfsLimitBytes = "268435456" // 256 MiB
	shmLimitBytes   = "67108864"  // 64 MiB
)

type bwrapCaps struct {
	disableUserns bool
	tmpfsSize     bool
}

type bwrapWrapper struct {
	bwrapPath string
	cfg       config.SandboxConfig
	workDir   string
	sbHome    string
	stateDir  string
	baseArgs  []string
}

func NewCommandSandbox(workDir string, cfg config.SandboxConfig) (CmdWrapper, string, error) {
	cfg = cfg.WithDefaults()
	if cfg.Mode == "off" {
		return nil, "", nil
	}
	if cfg.Mode != "strict" && cfg.Mode != "auto" {
		return nil, "", fmt.Errorf("invalid sandbox.mode %q (want strict, auto, or off)", cfg.Mode)
	}

	bwrapPath, err := exec.LookPath("bwrap")
	if err != nil {
		msg := "bubblewrap (bwrap) not found in PATH"
		if cfg.Mode == "auto" {
			return nil, msg + "; falling back to host-direct execution", nil
		}
		return nil, "", errors.New(msg)
	}

	realWork := evalSymlinksOr(workDir)
	hostHome, _ := os.UserHomeDir()
	hostHome = evalSymlinksOr(hostHome)
	if realWork == "/" || (hostHome != "" && realWork == hostHome) {
		return nil, "", fmt.Errorf("refusing to sandbox %q directly; launch inside a project directory", realWork)
	}

	caps, err := probeBwrap(bwrapPath)
	if err != nil {
		if cfg.Mode == "auto" {
			return nil, fmt.Sprintf("bwrap unavailable (%v); falling back to host-direct execution", err), nil
		}
		return nil, "", err
	}

	stateDir, err := os.MkdirTemp("", "cawder-sb-*")
	if err != nil {
		return nil, "", fmt.Errorf("create sandbox state dir: %w", err)
	}
	stateDir = evalSymlinksOr(stateDir)

	sbHome := sandboxHome
	if realWork == sbHome {
		sbHome = "/home/cawder-sandbox"
	}

	if err := initStateDir(stateDir, sbHome); err != nil {
		_ = os.RemoveAll(stateDir)
		return nil, "", err
	}

	w := &bwrapWrapper{
		bwrapPath: bwrapPath,
		cfg:       cfg,
		workDir:   realWork,
		sbHome:    sbHome,
		stateDir:  stateDir,
	}
	w.baseArgs = w.buildBaseArgs(caps, hostHome)
	return w, "", nil
}

func (w *bwrapWrapper) Close() error {
	if w.stateDir == "" {
		return nil
	}
	return os.RemoveAll(w.stateDir)
}

func (w *bwrapWrapper) WrapCommand(absCwd, shell string, shellArgs []string) (string, []string, []string, error) {
	args := make([]string, 0, len(w.baseArgs)+14+len(shellArgs))
	args = append(args, w.baseArgs...)

	// Mount workspace last so it overlays /tmp or /home if nested under them.
	args = append(args, "--bind", w.workDir, w.workDir)
	args = appendROIfExists(args, filepath.Join(w.workDir, ".cawder"))
	if w.cfg.ProtectGitHooks == nil || *w.cfg.ProtectGitHooks {
		hooks := filepath.Join(w.workDir, ".git", "hooks")
		if info, err := os.Stat(hooks); err == nil && info.IsDir() {
			args = append(args, "--ro-bind", hooks, hooks)
		}
	}

	args = append(args, "--chdir", absCwd, "--", shell)
	args = append(args, shellArgs...)

	return w.bwrapPath, args, []string{"PATH=/usr/bin:/bin", "LC_ALL=C.UTF-8"}, nil
}

func (w *bwrapWrapper) buildBaseArgs(caps bwrapCaps, hostHome string) []string {
	var args []string
	addTmpfs := func(perms, size, dest string) {
		if caps.tmpfsSize && size != "" {
			args = append(args, "--size", size)
		}
		args = append(args, "--perms", perms, "--tmpfs", dest)
	}

	// 1. Namespaces, capabilities & terminal isolation.
	args = append(args, "--unshare-all", "--unshare-user")
	if w.cfg.Network {
		args = append(args, "--share-net")
	}
	args = append(args, "--hostname", "sandbox", "--die-with-parent", "--new-session", "--cap-drop", "ALL")
	if caps.disableUserns {
		args = append(args, "--disable-userns")
	}

	// 2. Kernel filesystems & bounded scratch.
	args = append(args, "--proc", "/proc", "--dev", "/dev", "--dir", "/var", "--symlink", "../tmp", "/var/tmp", "--dir", "/run")
	addTmpfs("1777", shmLimitBytes, "/dev/shm")
	addTmpfs("1777", tmpfsLimitBytes, "/tmp")

	// 3. OS roots (handles both merged-/usr and split-/usr, plus arm64/NixOS).
	args = appendSystemRoots(args)

	// 4. Minimal /etc + synthetic passwd/group.
	for _, p := range []string{
		"/etc/ssl", "/etc/ca-certificates", "/etc/pki",
		"/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d",
		"/etc/alternatives", "/etc/nsswitch.conf",
	} {
		args = appendROIfExists(args, p)
	}
	args = appendResolvedRO(args, "/etc/os-release", "/etc/os-release")
	args = appendResolvedRO(args, "/etc/localtime", "/etc/localtime")
	args = append(args,
		"--ro-bind", filepath.Join(w.stateDir, "passwd"), "/etc/passwd",
		"--ro-bind", filepath.Join(w.stateDir, "group"), "/etc/group",
	)
	if w.cfg.Network {
		args = appendROIfExists(args, "/etc/hosts")
		args = appendResolvedRO(args, "/etc/resolv.conf", "/etc/resolv.conf")
	}

	// 5. Ephemeral isolated $HOME + session-persistent build cache.
	addTmpfs("0755", tmpfsLimitBytes, w.sbHome)
	args = append(args, "--bind", filepath.Join(w.stateDir, "cache"), filepath.Join(w.sbHome, ".cache"))

	// 6. PATH-driven toolchain discovery + explicit user paths.
	env := baseSandboxEnv(w.sbHome, w.cfg.PassEnv)
	if w.cfg.AutoToolchains == nil || *w.cfg.AutoToolchains {
		args = appendToolchainMounts(args, w.workDir, hostHome, w.sbHome, env)
	}
	for _, raw := range w.cfg.ROPaths {
		if src, dest := resolveUserMount(raw, w.workDir, hostHome, w.sbHome); src != "" && src != "/" {
			if _, err := os.Stat(src); err == nil {
				args = append(args, "--ro-bind", src, dest)
			}
		}
	}
	for _, raw := range w.cfg.RWPaths {
		if src, dest := resolveUserMount(raw, w.workDir, hostHome, w.sbHome); src != "" && src != "/" && src != hostHome {
			if _, err := os.Stat(src); err == nil {
				args = append(args, "--bind", src, dest)
			}
		}
	}

	// 7. Wipe environment and inject sanitized variables deterministically.
	args = append(args, "--clearenv")
	for _, k := range slices.Sorted(maps.Keys(env)) {
		args = append(args, "--setenv", k, env[k])
	}
	return args
}

func probeBwrap(bwrapPath string) (bwrapCaps, error) {
	helpOut, _ := exec.Command(bwrapPath, "--help").Output()
	caps := bwrapCaps{
		disableUserns: bytes.Contains(helpOut, []byte("--disable-userns")),
		tmpfsSize:     bytes.Contains(helpOut, []byte("--size")),
	}

	args := []string{"--unshare-all", "--unshare-user", "--die-with-parent", "--new-session", "--cap-drop", "ALL"}
	if caps.disableUserns {
		args = append(args, "--disable-userns")
	}
	args = appendSystemRoots(args)
	args = appendROIfExists(args, "/etc/ld.so.cache")
	args = appendROIfExists(args, "/etc/ld.so.conf")
	args = append(args, "--", "/bin/sh", "-c", "")

	var stderr bytes.Buffer
	cmd := exec.Command(bwrapPath, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "uid map") || strings.Contains(lower, "user namespace") || strings.Contains(lower, "permission denied") {
			return bwrapCaps{}, fmt.Errorf(
				"user namespace blocked (%s). On Ubuntu 24.04+, create /etc/apparmor.d/bwrap:\n"+
					"  abi <abi/4.0>,\n  include <tunables/global>\n  profile bwrap /usr/bin/bwrap flags=(unconfined) {\n    userns,\n  }\n"+
					"Then run: sudo systemctl reload apparmor", msg,
			)
		}
		return bwrapCaps{}, fmt.Errorf("%v (%s)", err, msg)
	}
	return caps, nil
}

func initStateDir(stateDir, sbHome string) error {
	if err := os.MkdirAll(filepath.Join(stateDir, "cache"), 0o755); err != nil {
		return err
	}
	uid, gid := strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
	passwd := fmt.Sprintf("sandbox:x:%s:%s::%s:/bin/sh\n", uid, gid, sbHome)
	group := fmt.Sprintf("sandbox:x:%s:\n", gid)
	if err := os.WriteFile(filepath.Join(stateDir, "passwd"), []byte(passwd), 0o444); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stateDir, "group"), []byte(group), 0o444)
}

func appendSystemRoots(args []string) []string {
	for _, p := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/lib32", "/nix"} {
		info, err := os.Lstat(p)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Readlink(p); err == nil {
				args = append(args, "--symlink", target, p)
			}
		} else {
			args = append(args, "--ro-bind", p, p)
		}
	}
	return args
}

func appendToolchainMounts(args []string, workDir, hostHome, sbHome string, env map[string]string) []string {
	seen := make(map[string]bool)
	mountRO := func(src, dest string) {
		if src == "" || src == "/" || src == hostHome || seen[dest] {
			return
		}
		if _, err := os.Stat(src); err == nil {
			seen[dest] = true
			args = append(args, "--ro-bind", src, dest)
		}
	}

	mountPrefixOrDir := func(dir string) {
		if dir == "" || isUnderAny(dir, "/usr", "/bin", "/sbin", "/nix", workDir) {
			return
		}
		if filepath.Base(dir) == "bin" {
			prefix := filepath.Dir(dir)
			if prefix != "/" && prefix != hostHome && filepath.Dir(prefix) != hostHome && prefix != filepath.Join(hostHome, ".local") {
				mountRO(prefix, prefix)
				return
			}
		}
		mountRO(dir, dir)
	}

	for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(entry) {
			continue
		}
		realDir := evalSymlinksOr(entry)
		if isUnderAny(realDir, "/usr", "/bin", "/sbin", "/nix") {
			continue
		}
		mountPrefixOrDir(realDir)
		if entries, err := os.ReadDir(realDir); err == nil {
			for _, e := range entries {
				if e.Type()&os.ModeSymlink == 0 {
					continue
				}
				if target, err := filepath.EvalSymlinks(filepath.Join(realDir, e.Name())); err == nil {
					mountPrefixOrDir(filepath.Dir(target))
				}
			}
		}
	}

	// Follow project .venv/bin/python* symlinks (e.g. uv-managed interpreters outside PATH).
	for _, name := range []string{"python", "python3"} {
		py := filepath.Join(workDir, ".venv", "bin", name)
		if info, err := os.Lstat(py); err == nil && info.Mode()&os.ModeSymlink != 0 {
			if target, err := filepath.EvalSymlinks(py); err == nil {
				mountPrefixOrDir(filepath.Dir(target))
			}
		}
	}

	// Read-only Go/Cargo caches only when those tools are installed.
	if _, err := exec.LookPath("go"); err == nil {
		var candidates []string
		if gomod := os.Getenv("GOMODCACHE"); gomod != "" {
			candidates = append(candidates, gomod)
		}
		if gp := os.Getenv("GOPATH"); gp != "" {
			candidates = append(candidates, filepath.Join(gp, "pkg", "mod"))
		}
		if hostHome != "" {
			candidates = append(candidates, filepath.Join(hostHome, "go", "pkg", "mod"))
		}
		if modCache := firstExistingDir(candidates...); modCache != "" {
			mountRO(modCache, modCache)
			env["GOMODCACHE"] = modCache
		}
	}
	if _, err := exec.LookPath("cargo"); err == nil {
		cargoHome := os.Getenv("CARGO_HOME")
		if cargoHome == "" && hostHome != "" {
			cargoHome = filepath.Join(hostHome, ".cargo")
		}
		if cargoHome != "" {
			for _, sub := range []string{"registry", "git"} {
				mountRO(filepath.Join(cargoHome, sub), filepath.Join(sbHome, ".cargo", sub))
			}
		}
		rustupHome := os.Getenv("RUSTUP_HOME")
		if rustupHome == "" && hostHome != "" {
			rustupHome = filepath.Join(hostHome, ".rustup")
		}
		if rustupHome != "" {
			mountRO(rustupHome, rustupHome)
			if _, err := os.Stat(rustupHome); err == nil {
				env["RUSTUP_HOME"] = rustupHome
			}
		}
	}
	return args
}

func baseSandboxEnv(sbHome string, passEnv []string) map[string]string {
	env := map[string]string{
		"HOME":            sbHome,
		"USER":            "sandbox",
		"TMPDIR":          "/tmp",
		"XDG_CACHE_HOME":  filepath.Join(sbHome, ".cache"),
		"XDG_CONFIG_HOME": filepath.Join(sbHome, ".config"),
		"XDG_DATA_HOME":   filepath.Join(sbHome, ".local/share"),
		"TERM":            "dumb",
		"NO_COLOR":        "1",
		"LANG":            firstNonEmpty(os.Getenv("LANG"), "C.UTF-8"),
		"PATH":            firstNonEmpty(os.Getenv("PATH"), "/usr/local/bin:/usr/bin:/bin"),
	}
	for _, k := range passEnv {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	return env
}

func resolveUserMount(raw, workDir, hostHome, sbHome string) (src, dest string) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "~" || raw == "~/" {
		return "", ""
	}
	if hostHome != "" && strings.HasPrefix(raw, "~/") {
		rel := strings.TrimPrefix(raw[2:], "/")
		if rel == "" {
			return "", ""
		}
		return evalSymlinksOr(filepath.Join(hostHome, rel)), filepath.Join(sbHome, rel)
	}
	p := os.ExpandEnv(raw)
	if !filepath.IsAbs(p) {
		p = filepath.Join(workDir, p)
	}
	p = evalSymlinksOr(p)
	return p, p
}

func appendROIfExists(args []string, p string) []string {
	if _, err := os.Stat(p); err == nil {
		return append(args, "--ro-bind", p, p)
	}
	return args
}

func appendResolvedRO(args []string, hostPath, dest string) []string {
	if real, err := filepath.EvalSymlinks(hostPath); err == nil {
		if _, err := os.Stat(real); err == nil {
			return append(args, "--ro-bind", real, dest)
		}
	}
	return args
}

func evalSymlinksOr(p string) string {
	if p == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return filepath.Clean(p)
}

func firstExistingDir(paths ...string) string {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return evalSymlinksOr(p)
		}
	}
	return ""
}

func isUnderAny(p string, roots ...string) bool {
	for _, r := range roots {
		if r == "" {
			continue
		}
		if p == r || strings.HasPrefix(p, r+"/") {
			return true
		}
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
