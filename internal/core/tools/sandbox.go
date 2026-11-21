package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

var destructivePatterns = []struct {
	re     *regexp.Regexp
	reason string
}{
	{regexp.MustCompile(`:\s*\(\)\s*\{\s*:\s*\|\s*:\s*&?\s*;?\s*\}\s*;\s*:`), "shell fork bomb"},
	{regexp.MustCompile(`\bmkfs(\.\w+)?\b`), "formats a filesystem"},
	{regexp.MustCompile(`\bdd\b[^|;\n]*\bof=/dev/`), "writes raw data directly to a block device"},
	{regexp.MustCompile(`\b(fdisk|parted|sgdisk|wipefs|diskpart)\b`), "modifies disk partitions"},
	{regexp.MustCompile(`\b(shutdown|reboot|halt|poweroff|stop-computer|restart-computer)\b`), "shuts down or restarts the machine"},
	{regexp.MustCompile(`\binit\s+[06]\b`), "changes the system runlevel"},
	{regexp.MustCompile(`\bformat\s+[a-z]:`), "formats a drive"},
	{regexp.MustCompile(`\b(vssadmin\b[^|;\n]*\bdelete|bcdedit|reg\s+delete\s+hklm)\b`), "modifies critical Windows system state"},
}

var rootPaths = map[string]bool{
	"/": true, "/*": true, "~": true, "~/": true, "~/*": true,
	"$home": true, "$home/": true, "$home/*": true,
	"$env:systemdrive": true, "$env:windir": true, "$env:systemroot": true,
	`c:\`: true, `c:\*`: true, "c:/": true, "c:/*": true,
}

type CmdWrapper func(cwd, shell string, args []string) (string, []string)

type Sandbox struct {
	rawDir  string
	dir     string
	root    *os.Root
	wrapCmd CmdWrapper
	tmpSeq  atomic.Uint64
}

func NewSandbox(dir string, wrapCmd ...CmdWrapper) (*Sandbox, error) {
	if dir == "" {
		dir = "."
	}
	rawAbs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("sandbox abs path: %w", err)
	}
	realAbs, err := filepath.EvalSymlinks(rawAbs)
	if err != nil {
		realAbs = rawAbs
	}
	root, err := os.OpenRoot(realAbs)
	if err != nil {
		return nil, fmt.Errorf("open sandbox root %s: %w", realAbs, err)
	}

	var wrapper CmdWrapper
	if len(wrapCmd) > 0 {
		wrapper = wrapCmd[0]
	}
	return &Sandbox{
		rawDir:  rawAbs,
		dir:     realAbs,
		root:    root,
		wrapCmd: wrapper,
	}, nil
}

func (s *Sandbox) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

func (s *Sandbox) Close() error {
	if s == nil || s.root == nil {
		return nil
	}
	return s.root.Close()
}

func (s *Sandbox) Resolve(p string) (string, error) {
	if s == nil || s.root == nil {
		return "", errors.New("sandbox not initialized")
	}
	if p == "" || p == "." {
		return ".", nil
	}
	clean := filepath.Clean(p)
	if filepath.IsAbs(clean) {
		for _, base := range []string{s.dir, s.rawDir} {
			rel, err := filepath.Rel(base, clean)
			if err == nil && !escapesRoot(rel) {
				return rel, nil
			}
		}
		return "", fmt.Errorf("path %q is outside workspace %s", p, s.dir)
	}
	if escapesRoot(clean) {
		return "", fmt.Errorf("path %q escapes workspace", p)
	}
	return clean, nil
}

func escapesRoot(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (s *Sandbox) FS() fs.FS {
	if s == nil || s.root == nil {
		return nil
	}
	return s.root.FS()
}

func (s *Sandbox) Stat(p string) (fs.FileInfo, error) {
	rel, err := s.Resolve(p)
	if err != nil {
		return nil, err
	}
	return s.root.Stat(rel)
}

func (s *Sandbox) Open(p string) (*os.File, error) {
	rel, err := s.Resolve(p)
	if err != nil {
		return nil, err
	}
	return s.root.Open(rel)
}

func (s *Sandbox) ReadDir(p string) ([]fs.DirEntry, error) {
	rel, err := s.Resolve(p)
	if err != nil {
		return nil, err
	}
	return fs.ReadDir(s.root.FS(), filepath.ToSlash(rel))
}

func (s *Sandbox) ReadFileStat(p string) ([]byte, fs.FileInfo, error) {
	rel, err := s.Resolve(p)
	if err != nil {
		return nil, nil, err
	}
	f, err := s.root.Open(rel)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if info.IsDir() {
		return nil, nil, fmt.Errorf("%s is a directory", p)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}
	return data, info, nil
}

func (s *Sandbox) WriteFileAtomic(p string, data []byte, mode fs.FileMode) error {
	rel, err := s.Resolve(p)
	if err != nil {
		return err
	}
	if rel == "." {
		return errors.New("cannot write to workspace root directory")
	}

	parent := filepath.Dir(rel)
	if parent != "." {
		if err := s.root.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}

	tmp := filepath.Join(parent, fmt.Sprintf(".cawder-%d-%d.tmp", os.Getpid(), s.tmpSeq.Add(1)))
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = s.root.Remove(tmp)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if runtime.GOOS != "windows" {
		if err := f.Chmod(mode); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := s.root.Rename(tmp, rel); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (s *Sandbox) PrepareCommand(ctx context.Context, command, cwd string) (*exec.Cmd, error) {
	if s == nil || s.root == nil {
		return nil, errors.New("sandbox not initialized")
	}
	if reason := blockedReason(command); reason != "" {
		return nil, fmt.Errorf("refused command: %s", reason)
	}

	relCwd, err := s.Resolve(cwd)
	if err != nil {
		return nil, err
	}
	info, err := s.root.Stat(relCwd)
	if err != nil {
		return nil, fmt.Errorf("invalid cwd: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("invalid cwd: not a directory: %s", cwd)
	}

	absCwd := s.dir
	if relCwd != "." {
		absCwd = filepath.Join(s.dir, relCwd)
	}

	shell, shellArgs := "/bin/sh", []string{"-c", command}
	if runtime.GOOS == "windows" {
		shell, shellArgs = "cmd", []string{"/C", command}
	}
	if s.wrapCmd != nil {
		shell, shellArgs = s.wrapCmd(absCwd, shell, shellArgs)
	}

	cmd := exec.CommandContext(ctx, shell, shellArgs...)
	cmd.Dir = absCwd
	setPlatformAttrs(cmd)
	cmd.Cancel = func() error { return killProcessTree(cmd) }
	cmd.WaitDelay = 3 * time.Second
	return cmd, nil
}

func blockedReason(rawCommand string) string {
	lower := strings.ToLower(rawCommand)
	if hasRecursiveRootOp(lower, []string{"rm", "remove-item"}, "rf") {
		return "recursive force-delete of a root path"
	}
	if hasRecursiveRootOp(lower, []string{"chmod", "chown"}, "r") {
		return "recursive permission change on a root path"
	}
	for _, p := range destructivePatterns {
		if p.re.MatchString(lower) {
			return p.reason
		}
	}
	return ""
}

func hasRecursiveRootOp(lower string, verbs []string, requiredFlags string) bool {
	verbSet := make(map[string]bool, len(verbs))
	for _, v := range verbs {
		verbSet[v] = true
	}

	normalized := strings.NewReplacer(
		"&&", " && ", "||", " || ", ";", " ; ",
		"|", " | ", "&", " & ", "(", " ( ", ")", " ) ",
	).Replace(lower)
	fields := strings.Fields(normalized)

	hasFlags := func(have map[rune]bool) bool {
		for _, r := range requiredFlags {
			if !have[r] {
				return false
			}
		}
		return true
	}

	for i := 0; i < len(fields); i++ {
		if !verbSet[fields[i]] {
			continue
		}
		have := map[rune]bool{}
		sawRoot := false
		for j := i + 1; j < len(fields); j++ {
			tok := fields[j]
			if tok == ";" || tok == "&&" || tok == "||" || tok == "|" || tok == "&" || tok == ")" {
				break
			}
			cleaned := strings.Trim(tok, `"'`)
			if rootPaths[cleaned] {
				sawRoot = true
				continue
			}
			switch cleaned {
			case "--recursive", "-recurse":
				have['r'] = true
			case "--force", "-force":
				have['f'] = true
			default:
				if strings.HasPrefix(cleaned, "-") && !strings.HasPrefix(cleaned, "--") {
					for _, r := range cleaned[1:] {
						have[r] = true
					}
				}
			}
		}
		if sawRoot && hasFlags(have) {
			return true
		}
	}
	return false
}
