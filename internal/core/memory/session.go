package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const DefaultSnippetLength = 60

type SessionMeta struct {
	ID      string
	Path    string
	Snippet string
	ModTime time.Time
}

type Session struct {
	SessionMeta
	history     []Message
	store       *Store
	sessionsDir string
	dataDir     string
	projectSlug string
}

func (s *Session) Append(m Message) error {
	return s.store.AppendMessage(m)
}

func (s *Session) Close() error {
	return s.store.Close()
}

func (s *Session) History() []Message {
	return s.history
}
func (s *Session) MemoryPaths() (projectFile, globalFile, sessionsDir string) {
	if s == nil {
		return "", "", ""
	}
	sessDir := s.sessionsDir
	if sessDir == "" && s.Path != "" {
		sessDir = filepath.Dir(s.Path)
	}
	if s.dataDir != "" && s.projectSlug != "" {
		return filepath.Join(s.dataDir, "memory", s.projectSlug, "MEMORY.md"),
			filepath.Join(s.dataDir, "memory", "global.md"),
			sessDir
	}
	if sessDir != "" {
		return filepath.Join(sessDir, "memory", "MEMORY.md"),
			filepath.Join(sessDir, "memory", "global.md"),
			sessDir
	}
	return "", "", ""
}

type SessionManager struct {
	dir         string
	dataDir     string
	projectSlug string

	mu     sync.Mutex
	active *Session
}

func NewSessionManager(dir string) (*SessionManager, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create sessions dir: %w", err)
	}
	return &SessionManager{dir: dir}, nil
}

func NewProjectSessionManager(dirName, workDir string) (*SessionManager, error) {
	dataDir, slug, err := projectSlugAndDataDir(dirName, workDir)
	if err != nil {
		return nil, err
	}
	sm, err := NewSessionManager(filepath.Join(dataDir, "sessions", slug))
	if err != nil {
		return nil, err
	}
	sm.dataDir = dataDir
	sm.projectSlug = slug
	return sm, nil
}

func ProjectSessionDir(dirName, workDir string) (string, error) {
	dataDir, slug, err := projectSlugAndDataDir(dirName, workDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dataDir, "sessions", slug), nil
}

func ProjectMemoryPaths(dirName, workDir string) (projectFile, globalFile, sessionsDir string, err error) {
	dataDir, slug, err := projectSlugAndDataDir(dirName, workDir)
	if err != nil {
		return "", "", "", err
	}
	return filepath.Join(dataDir, "memory", slug, "MEMORY.md"),
		filepath.Join(dataDir, "memory", "global.md"),
		filepath.Join(dataDir, "sessions", slug),
		nil
}

func projectSlugAndDataDir(dirName, workDir string) (dataDir, slug string, err error) {
	dataDir, err = userAppDataDir(dirName)
	if err != nil {
		return "", "", err
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		abs = filepath.Clean(workDir)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}

	sum := sha256.Sum256([]byte(abs))
	slug = sanitizeSessionSlug(filepath.Base(abs)) + "-" + hex.EncodeToString(sum[:6])
	return dataDir, slug, nil
}

func userAppDataDir(dirName string) (string, error) {
	app := strings.TrimPrefix(filepath.Base(filepath.Clean(dirName)), ".")
	if app == "" || app == "." {
		app = "cawder"
	}

	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" && filepath.IsAbs(xdg) {
			return filepath.Join(xdg, app), nil
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, ".local", "share", app), nil
		}
	}

	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, app), nil
}

func sanitizeSessionSlug(base string) string {
	var b strings.Builder
	for i := 0; i < len(base) && b.Len() < 32; i++ {
		c := base[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	s := strings.Trim(b.String(), "._")
	if s == "" {
		return "project"
	}
	return s
}

func (sm *SessionManager) List() ([]SessionMeta, error) {
	entries, err := os.ReadDir(sm.dir)
	if err != nil {
		return nil, fmt.Errorf("read sessions dir: %w", err)
	}
	out := make([]SessionMeta, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		path := filepath.Join(sm.dir, e.Name())

		snippet, err := firstUserSnippet(path, DefaultSnippetLength)
		if err != nil {
			snippet = "Couldn't load snippet"
		}

		out = append(out, SessionMeta{
			ID:      strings.TrimSuffix(e.Name(), ".jsonl"),
			Path:    path,
			Snippet: snippet,
			ModTime: info.ModTime(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ModTime.After(out[j].ModTime)
	})
	return out, nil
}

func firstUserSnippet(path string, maxChars int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("open store %s: %w", path, err)
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	for {
		var m Message
		if err := dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				return "", nil
			}
			return "", fmt.Errorf("decode message: %w", err)
		}
		if m.Role == RoleUser && m.Content != "" {
			return truncateSnippet(m.Content, maxChars), nil
		}
	}
}

func truncateSnippet(s string, maxChars int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= maxChars {
		return s
	}
	return string(r[:maxChars]) + "…"
}

func (sm *SessionManager) Create() (*Session, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if err := sm.closeActiveLocked(); err != nil {
		return nil, err
	}
	id := time.Now().Format("20060102-150405.000")
	path := filepath.Join(sm.dir, id+".jsonl")
	store := NewStore(path)
	session := &Session{
		SessionMeta: SessionMeta{ID: id, Path: path, ModTime: time.Now()},
		store:       store,
		sessionsDir: sm.dir,
		dataDir:     sm.dataDir,
		projectSlug: sm.projectSlug,
	}
	sm.active = session
	return session, nil
}

func (sm *SessionManager) Open(id string) (*Session, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if err := sm.closeActiveLocked(); err != nil {
		return nil, err
	}
	path := filepath.Join(sm.dir, id+".jsonl")
	history, err := LoadHistory(path)
	if err != nil {
		return nil, err
	}

	store := NewStore(path)
	modTime := time.Now()
	if info, err := os.Stat(path); err == nil {
		modTime = info.ModTime()
	}
	session := &Session{
		SessionMeta: SessionMeta{ID: id, Path: path, ModTime: modTime},
		store:       store,
		history:     history,
		sessionsDir: sm.dir,
		dataDir:     sm.dataDir,
		projectSlug: sm.projectSlug,
	}
	sm.active = session
	return session, nil
}

func (sm *SessionManager) Close() error {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.closeActiveLocked()
}

func (sm *SessionManager) closeActiveLocked() error {
	if sm.active == nil {
		return nil
	}
	err := sm.active.Close()
	sm.active = nil
	return err
}
