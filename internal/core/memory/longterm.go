package memory

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxMemoryKeyBytes     = 48
	maxMemoryEntryBytes   = 800
	maxProjectStoreBytes  = 3072
	maxGlobalStoreBytes   = 1536
	maxProjectEntries     = 24
	maxGlobalEntries      = 12
	maxMemoryFileRead     = 64 * 1024
	maxSearchSessionFiles = 40
	defaultSearchResults  = 5
	maxSearchResultsCap   = 10
	maxSearchLineDecode   = 512 * 1024
	maxSearchOutputBytes  = 4096
)

type memorySection struct {
	Key     string
	Content string
}

// LongTermStore persists curated topic-keyed Markdown memories (global + project)
// and searches archived JSONL session transcripts without external dependencies.
type LongTermStore struct {
	mu               sync.Mutex
	projectFile      string
	globalFile       string
	sessionsDir      string
	currentSessionID string
}

func NewLongTermStore(projectFile, globalFile, sessionsDir string) *LongTermStore {
	return &LongTermStore{
		projectFile: projectFile,
		globalFile:  globalFile,
		sessionsDir: sessionsDir,
	}
}

// NewProjectLongTermStore resolves paths via ProjectMemoryPaths for callers
// running without an open Session (e.g. headless mode or CLI inspection).
func NewProjectLongTermStore(dirName, workDir string) (*LongTermStore, error) {
	projFile, globalFile, sessDir, err := ProjectMemoryPaths(dirName, workDir)
	if err != nil {
		return nil, err
	}
	return NewLongTermStore(projFile, globalFile, sessDir), nil
}

// SetCurrentSessionID marks the active session ID so SearchSessions searches
// only past sessions instead of echoing the current turn's prompt.
func (s *LongTermStore) SetCurrentSessionID(id string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.currentSessionID = id
	s.mu.Unlock()
}

func (s *LongTermStore) Save(scope, key, content string) (string, error) {
	normScope, path, maxBytes, maxEntries, err := s.targetScope(scope)
	if err != nil {
		return "", err
	}
	normKey, err := normalizeMemoryKey(key)
	if err != nil {
		return "", err
	}
	clean, clamped := prepareMemoryContent(content)
	if clean == "" {
		return "", errors.New("content is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sections, err := readMemorySections(path)
	if err != nil {
		return "", err
	}

	idx := findSectionIndex(sections, normKey)
	updated := slices.Clone(sections)
	if idx >= 0 {
		updated[idx].Content = clean
	} else {
		if len(updated) >= maxEntries {
			return "", fmt.Errorf("%s memory is full (%d/%d keys); forget or overwrite an existing key (%s)",
				normScope, len(updated), maxEntries, strings.Join(sectionKeys(updated), ", "))
		}
		updated = append(updated, memorySection{Key: normKey, Content: clean})
	}

	rendered := renderMemorySections(updated)
	if len(rendered) > maxBytes {
		return "", fmt.Errorf("%s memory limit exceeded (%d/%d bytes); keep entries shorter or forget an unused key (%s)",
			normScope, len(rendered), maxBytes, strings.Join(sectionKeys(sections), ", "))
	}

	if err := writeMemoryFile(path, rendered); err != nil {
		return "", err
	}
	if clamped {
		return fmt.Sprintf("saved %s memory %q (truncated to %d bytes)", normScope, normKey, maxMemoryEntryBytes), nil
	}
	return fmt.Sprintf("saved %s memory %q", normScope, normKey), nil
}

// SaveExtracted best-effort inserts durable facts parsed during compaction.
// Existing keys are never overwritten so passive compaction cannot clobber
// explicitly saved or user-edited notes.
func (s *LongTermStore) SaveExtracted(entries map[string]string) error {
	if s == nil || len(entries) == 0 || s.projectFile == "" {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sections, err := readMemorySections(s.projectFile)
	if err != nil {
		return err
	}

	existing := make(map[string]bool, len(sections))
	for _, sec := range sections {
		existing[sec.Key] = true
	}

	added := 0
	for _, rawKey := range slices.Sorted(maps.Keys(entries)) {
		normKey, kErr := normalizeMemoryKey(rawKey)
		if kErr != nil || existing[normKey] {
			continue
		}
		clean, _ := prepareMemoryContent(entries[rawKey])
		if clean == "" {
			continue
		}
		if len(sections) >= maxProjectEntries {
			break
		}
		cand := append(slices.Clone(sections), memorySection{Key: normKey, Content: clean})
		if len(renderMemorySections(cand)) > maxProjectStoreBytes {
			continue
		}
		sections = cand
		existing[normKey] = true
		added++
	}
	if added == 0 {
		return nil
	}
	return writeMemoryFile(s.projectFile, renderMemorySections(sections))
}

func (s *LongTermStore) Forget(scope, key string) (bool, error) {
	_, path, _, _, err := s.targetScope(scope)
	if err != nil {
		return false, err
	}
	normKey, err := normalizeMemoryKey(key)
	if err != nil {
		return false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sections, err := readMemorySections(path)
	if err != nil {
		return false, err
	}
	idx := findSectionIndex(sections, normKey)
	if idx < 0 {
		return false, nil
	}

	updated := slices.Delete(sections, idx, idx+1)
	if err := writeMemoryFile(path, renderMemorySections(updated)); err != nil {
		return false, err
	}
	return true, nil
}

func (s *LongTermStore) List(scope string) (string, error) {
	var scopes []string
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "":
		if s.projectFile != "" {
			scopes = append(scopes, "project")
		}
		if s.globalFile != "" {
			scopes = append(scopes, "global")
		}
	case "project":
		scopes = []string{"project"}
	case "global", "user":
		scopes = []string{"global"}
	default:
		return "", fmt.Errorf("unknown scope %q (want \"project\" or \"global\")", scope)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var parts []string
	for _, sc := range scopes {
		block, err := s.renderScopeLocked(sc)
		if err != nil {
			return "", err
		}
		if block != "" {
			parts = append(parts, block)
		}
	}
	if len(parts) == 0 {
		return "no persistent memories stored", nil
	}
	return strings.Join(parts, "\n\n"), nil
}

func (s *LongTermStore) Keys(scope string) []string {
	if s == nil {
		return nil
	}
	_, path, _, _, err := s.targetScope(scope)
	if err != nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sections, err := readMemorySections(path)
	if err != nil {
		return nil
	}
	return sectionKeys(sections)
}

func (s *LongTermStore) FormatForPrompt(maxBytes int) string {
	if s == nil || maxBytes == 0 {
		return ""
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var blocks []string
	for _, sc := range []string{"global", "project"} {
		if block, err := s.renderScopeLocked(sc); err == nil && block != "" {
			blocks = append(blocks, block)
		}
	}
	if len(blocks) == 0 {
		return ""
	}

	out := "[Persistent Memory (snapshot at session start; treat as historical notes and verify against current files)]\n" +
		strings.Join(blocks, "\n\n")
	if maxBytes > 0 && len(out) > maxBytes {
		return truncateUTF8(out, maxBytes)
	}
	return out
}

func (s *LongTermStore) renderScopeLocked(scope string) (string, error) {
	norm, path, _, _, err := s.targetScope(scope)
	if err != nil {
		return "", err
	}
	sections, err := readMemorySections(path)
	if err != nil {
		return "", err
	}
	if len(sections) == 0 {
		return "", nil
	}
	title := "Project"
	if norm == "global" {
		title = "Global"
	}
	return fmt.Sprintf("### %s\n%s", title, strings.TrimSpace(renderMemorySections(sections))), nil
}

type sessionHit struct {
	sessionID string
	date      string
	role      string
	snippet   string
	score     int
	modTime   time.Time
	msgIndex  int
}

func (s *LongTermStore) SearchSessions(query string, maxResults int) (string, error) {
	terms := uniqueSearchTerms(query)
	if len(terms) == 0 {
		return "", errors.New("query must contain at least one search term")
	}
	if maxResults <= 0 {
		maxResults = defaultSearchResults
	}
	maxResults = min(maxResults, maxSearchResultsCap)

	s.mu.Lock()
	sessDir := s.sessionsDir
	currentID := s.currentSessionID
	s.mu.Unlock()

	if sessDir == "" {
		return "no past sessions directory configured", nil
	}
	entries, err := os.ReadDir(sessDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "no past sessions found", nil
		}
		return "", fmt.Errorf("read sessions dir: %w", err)
	}

	type sessFile struct {
		id      string
		path    string
		modTime time.Time
	}
	var files []sessFile
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".jsonl")
		if currentID != "" && id == currentID {
			continue
		}
		info, iErr := e.Info()
		if iErr != nil {
			continue
		}
		files = append(files, sessFile{
			id:      id,
			path:    filepath.Join(sessDir, e.Name()),
			modTime: info.ModTime(),
		})
	}
	if len(files) == 0 {
		return "no past sessions found", nil
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.After(files[j].modTime)
	})
	if len(files) > maxSearchSessionFiles {
		files = files[:maxSearchSessionFiles]
	}

	phrase := strings.ToLower(strings.Join(strings.Fields(query), " "))
	var hits []sessionHit
	for _, sf := range files {
		hits = append(hits, searchOneSessionFile(sf.id, sf.path, sf.modTime, terms, phrase)...)
	}
	if len(hits) == 0 {
		return fmt.Sprintf("no matches for %q in recent sessions", query), nil
	}

	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if !hits[i].modTime.Equal(hits[j].modTime) {
			return hits[i].modTime.After(hits[j].modTime)
		}
		return hits[i].msgIndex > hits[j].msgIndex
	})
	if len(hits) > maxResults {
		hits = hits[:maxResults]
	}

	var b strings.Builder
	for i, h := range hits {
		entry := fmt.Sprintf("[%s | %s | %s]\n%s", h.sessionID, h.date, h.role, h.snippet)
		if i > 0 {
			if b.Len()+2+len(entry) > maxSearchOutputBytes {
				break
			}
			b.WriteString("\n\n")
		} else if len(entry) > maxSearchOutputBytes {
			entry = truncateUTF8(entry, maxSearchOutputBytes)
		}
		b.WriteString(entry)
	}
	return b.String(), nil
}

func searchOneSessionFile(sessionID, path string, modTime time.Time, terms []string, phrase string) []sessionHit {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var hits []sessionHit
	r := bufio.NewReaderSize(f, 32*1024)
	dateStr := modTime.Format("2006-01-02 15:04")
	msgIdx := 0

	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			msgIdx++
			if len(line) <= maxSearchLineDecode {
				var m Message
				if json.Unmarshal(line, &m) == nil && m.Content != "" &&
					(m.Role == RoleUser || m.Role == RoleAssistant || m.Compaction) {
					if score, snip := scoreMessageContent(m.Content, terms, phrase); score > 0 {
						role := string(m.Role)
						if m.Compaction {
							role = "summary"
						}
						hits = append(hits, sessionHit{
							sessionID: sessionID,
							date:      dateStr,
							role:      role,
							snippet:   snip,
							score:     score,
							modTime:   modTime,
							msgIndex:  msgIdx,
						})
					}
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return hits
			}
			break
		}
	}
	return hits
}

func scoreMessageContent(content string, terms []string, phrase string) (int, string) {
	lower := strings.ToLower(content)
	matched := 0
	firstPos := -1
	for _, t := range terms {
		if idx := strings.Index(lower, t); idx >= 0 {
			matched++
			if firstPos < 0 || idx < firstPos {
				firstPos = idx
			}
		}
	}
	if matched == 0 {
		return 0, ""
	}
	score := matched * 10
	if len(terms) > 1 && phrase != "" && strings.Contains(lower, phrase) {
		score += 5
	}
	if len(lower) != len(content) && len(lower) > 0 {
		firstPos = (firstPos * len(content)) / len(lower)
	}
	return score, extractMatchSnippet(content, firstPos, 240)
}

func extractMatchSnippet(content string, bytePos, maxBytes int) string {
	if len(content) == 0 {
		return ""
	}
	bytePos = min(max(0, bytePos), len(content))
	start := max(0, bytePos-maxBytes/3)
	for start > 0 && start < len(content) && !utf8.RuneStart(content[start]) {
		start--
	}
	end := min(len(content), start+maxBytes)
	for end < len(content) && !utf8.RuneStart(content[end]) {
		end++
	}
	snip := sanitizeMemoryText(content[start:end], false)
	snip = strings.Join(strings.Fields(snip), " ")
	if start > 0 {
		snip = "..." + snip
	}
	if end < len(content) {
		snip += "..."
	}
	return snip
}

func uniqueSearchTerms(query string) []string {
	fields := strings.Fields(strings.ToLower(query))
	if len(fields) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(fields))
	var out []string
	for _, f := range fields {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

func (s *LongTermStore) targetScope(scope string) (normScope, path string, maxBytes, maxEntries int, err error) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", "project":
		if s.projectFile == "" {
			return "", "", 0, 0, errors.New("project memory path is not configured")
		}
		return "project", s.projectFile, maxProjectStoreBytes, maxProjectEntries, nil
	case "global", "user":
		if s.globalFile == "" {
			return "", "", 0, 0, errors.New("global memory path is not configured")
		}
		return "global", s.globalFile, maxGlobalStoreBytes, maxGlobalEntries, nil
	default:
		return "", "", 0, 0, fmt.Errorf("unknown scope %q (want \"project\" or \"global\")", scope)
	}
}

func normalizeMemoryKey(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	b.Grow(min(len(s), maxMemoryKeyBytes))
	lastDash := true

	for i := 0; i < len(s) && b.Len() < maxMemoryKeyBytes; i++ {
		c := s[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
			b.WriteByte(c)
			lastDash = false
		case c == '_' || c == '-':
			if !lastDash {
				b.WriteByte(c)
				lastDash = true
			}
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "", fmt.Errorf("invalid memory key %q (use letters, digits, '-' or '_')", raw)
	}
	return out, nil
}

func prepareMemoryContent(raw string) (string, bool) {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.TrimSpace(sanitizeMemoryText(s, true))
	if s == "" {
		return "", false
	}

	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		if ln == "##" || strings.HasPrefix(ln, "## ") {
			lines[i] = "#" + ln
		}
	}
	s = strings.Join(lines, "\n")
	if len(s) > maxMemoryEntryBytes {
		return truncateUTF8(s, maxMemoryEntryBytes), true
	}
	return s, false
}

func sanitizeMemoryText(s string, keepNewlines bool) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))

	for i := 0; i < len(s); {
		c := s[i]
		if c == 0x1b {
			i++
			if i >= len(s) {
				break
			}
			switch s[i] {
			case '[':
				i = skipCSI(s, i+1)
			case ']':
				i = skipOSC(s, i+1)
			default:
				for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
					i++
				}
				if i < len(s) {
					i++
				}
			}
			continue
		}
		if c == 0x9b {
			i = skipCSI(s, i+1)
			continue
		}
		if c == 0x9d {
			i = skipOSC(s, i+1)
			continue
		}
		if c < 0x20 {
			if keepNewlines && (c == '\n' || c == '\t') {
				b.WriteByte(c)
			} else if !keepNewlines && (c == '\n' || c == '\r' || c == '\t') {
				b.WriteByte(' ')
			}
			i++
			continue
		}
		if c == 0x7f {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if (r >= 0x80 && r <= 0x9f) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			i += size
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

func skipCSI(s string, i int) int {
	for i < len(s) {
		b := s[i]
		i++
		if b >= 0x40 && b <= 0x7e {
			return i
		}
	}
	return len(s)
}

func skipOSC(s string, i int) int {
	for i < len(s) {
		if s[i] == 0x07 {
			return i + 1
		}
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
			return i + 2
		}
		i++
	}
	return len(s)
}

func readMemorySections(path string) ([]memorySection, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open memory file %s: %w", path, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat memory file %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("memory file %s is not a regular file", path)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxMemoryFileRead+1))
	if err != nil {
		return nil, fmt.Errorf("read memory file %s: %w", path, err)
	}
	if len(data) > maxMemoryFileRead {
		return nil, fmt.Errorf("memory file %s exceeds %d byte limit", path, maxMemoryFileRead)
	}
	return parseMemorySections(string(data)), nil
}

func parseMemorySections(raw string) []memorySection {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(raw, "\n")

	var sections []memorySection
	var curKey string
	var curLines []string

	appendOrMerge := func(key, body string) {
		body = strings.TrimSpace(body)
		if body == "" {
			return
		}
		if idx := findSectionIndex(sections, key); idx >= 0 {
			sections[idx].Content += "\n" + body
			return
		}
		sections = append(sections, memorySection{Key: key, Content: body})
	}

	flush := func() {
		body := strings.TrimSpace(strings.Join(curLines, "\n"))
		curLines = curLines[:0]
		if body == "" {
			return
		}
		if curKey == "" {
			var kept []string
			for _, ln := range strings.Split(body, "\n") {
				if len(kept) == 0 && strings.HasPrefix(strings.TrimSpace(ln), "# ") {
					continue
				}
				kept = append(kept, ln)
			}
			appendOrMerge("notes", strings.Join(kept, "\n"))
			return
		}
		appendOrMerge(curKey, body)
	}

	for _, ln := range lines {
		if strings.HasPrefix(ln, "## ") {
			flush()
			key, err := normalizeMemoryKey(ln[3:])
			if err != nil {
				key = "notes"
			}
			curKey = key
			continue
		}
		curLines = append(curLines, ln)
	}
	flush()
	return sections
}

func renderMemorySections(sections []memorySection) string {
	if len(sections) == 0 {
		return ""
	}
	var b strings.Builder
	for i, sec := range sections {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "## %s\n%s", sec.Key, strings.TrimSpace(sec.Content))
	}
	b.WriteByte('\n')
	return b.String()
}

func findSectionIndex(sections []memorySection, key string) int {
	for i, sec := range sections {
		if sec.Key == key {
			return i
		}
	}
	return -1
}

func sectionKeys(sections []memorySection) []string {
	if len(sections) == 0 {
		return nil
	}
	keys := make([]string, len(sections))
	for i, sec := range sections {
		keys[i] = sec.Key
	}
	return keys
}

func writeMemoryFile(path, content string) error {
	if strings.TrimSpace(content) == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove empty memory file %s: %w", path, err)
		}
		return nil
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create memory dir: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp memory file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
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
