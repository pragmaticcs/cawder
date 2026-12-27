package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/pragmaticcs/cawder/internal/core"
	"github.com/pragmaticcs/cawder/internal/core/config"
	mcpclient "github.com/pragmaticcs/cawder/internal/core/mcp"
	"github.com/pragmaticcs/cawder/internal/core/memory"
	tui "github.com/pragmaticcs/cawder/internal/ui"
)

const (
	configDir      = ".cawder"
	configFile     = "conf.toml"
	systemFile     = "SYSTEM.md"
	maxPromptBytes = 1 << 20 // 1 MiB
)

type options struct {
	printMode    bool
	model        string
	continueLast bool
	sessionID    string
	noSession    bool
	output       string
	noMCP        bool
	allowMCP     bool
	quiet        bool
}

func (o options) hasHeadlessFlags() bool {
	return o.continueLast || o.sessionID != "" || o.noSession ||
		o.output != "" || o.noMCP || o.allowMCP || o.quiet
}

func (o options) validate() error {
	if o.output != "" && o.output != "text" && o.output != "jsonl" {
		return fmt.Errorf("invalid --output %q (want text or jsonl)", o.output)
	}
	if o.noSession && (o.continueLast || o.sessionID != "") {
		return errors.New("--no-session cannot be used with --continue or --session")
	}
	if o.continueLast && o.sessionID != "" {
		return errors.New("--continue and --session cannot be used together")
	}
	if o.sessionID != "" && !isValidSessionID(o.sessionID) {
		return fmt.Errorf("invalid session id %q", o.sessionID)
	}
	return nil
}

func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts, posArgs, err := parseArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if err := opts.validate(); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 2
	}

	tty := isTerminal(stdin)
	headless := opts.printMode || !tty
	if !headless {
		if len(posArgs) > 0 {
			fmt.Fprintln(stderr, "error: positional prompt requires -p/--print (or piped stdin)")
			return 2
		}
		if opts.hasHeadlessFlags() {
			fmt.Fprintln(stderr, "error: headless flags require -p/--print (or piped stdin)")
			return 2
		}
	}

	var prompt string
	if headless {
		prompt, err = resolvePrompt(posArgs, stdin, tty)
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 2
		}
	}

	cfg, err := config.LoadConfig(configDir, configFile)
	if err != nil {
		fmt.Fprintln(stderr, "error running cawder:", err)
		return 1
	}
	system, err := config.LoadSystemPrompt(configDir, systemFile)
	if err != nil {
		fmt.Fprintln(stderr, "error running cawder:", err)
		return 1
	}
	cfg.System = system

	if opts.model != "" {
		if _, ok := cfg.Models[opts.model]; !ok {
			avail := strings.Join(slices.Sorted(maps.Keys(cfg.Models)), ", ")
			fmt.Fprintf(stderr, "error: unknown model %q (available: %s)\n", opts.model, avail)
			return 1
		}
		cfg.Selected = opts.model
	}

	if !headless {
		if err := runTUI(*cfg); err != nil {
			fmt.Fprintln(stderr, "error running cawder:", err)
			return 1
		}
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := runHeadless(ctx, *cfg, opts, prompt, stdout, stderr); err != nil {
		if errors.Is(err, context.Canceled) {
			return 130
		}
		fmt.Fprintln(stderr, "error running cawder:", err)
		return 1
	}
	return 0
}

func parseArgs(args []string, stderr io.Writer) (options, []string, error) {
	var o options
	fs := flag.NewFlagSet("cawder", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, `Usage:
  cawder [flags]               Launch interactive TUI
  cawder -p [flags] <prompt>   Run headless and print response
  echo "..." | cawder [flags]  Run headless reading prompt from stdin

Flags (must appear before positional prompt):
  -p, --print          run headless (print response and exit)
  -m, --model <name>   model key from config to use
  -c, --continue       continue the most recent project session (headless)
  -s, --session <id>   resume a specific project session ID (headless)
      --no-session     do not persist session transcript (headless)
      --output <fmt>   headless output format: text (default) or jsonl
      --no-mcp         disable MCP servers for this run (headless)
      --allow-mcp      auto-approve unsandboxed MCP tool calls (headless)
  -q, --quiet          suppress status, reasoning, and tool logs on stderr
`)
	}

	fs.BoolVar(&o.printMode, "p", false, "")
	fs.BoolVar(&o.printMode, "print", false, "")
	fs.StringVar(&o.model, "m", "", "")
	fs.StringVar(&o.model, "model", "", "")
	fs.BoolVar(&o.continueLast, "c", false, "")
	fs.BoolVar(&o.continueLast, "continue", false, "")
	fs.StringVar(&o.sessionID, "s", "", "")
	fs.StringVar(&o.sessionID, "session", "", "")
	fs.BoolVar(&o.noSession, "no-session", false, "")
	fs.StringVar(&o.output, "output", "", "")
	fs.BoolVar(&o.noMCP, "no-mcp", false, "")
	fs.BoolVar(&o.allowMCP, "allow-mcp", false, "")
	fs.BoolVar(&o.quiet, "q", false, "")
	fs.BoolVar(&o.quiet, "quiet", false, "")

	if err := fs.Parse(args); err != nil {
		return options{}, nil, err
	}
	o.output = strings.ToLower(strings.TrimSpace(o.output))
	return o, fs.Args(), nil
}

func runTUI(cfg config.AgentConfig) error {
	sessions, err := memory.NewProjectSessionManager(configDir, ".")
	if err != nil {
		return err
	}
	defer func() { _ = sessions.Close() }()

	app, err := tui.New(cfg, sessions)
	if err != nil {
		return err
	}
	_, err = tea.NewProgram(app, tea.WithAltScreen()).Run()
	return err
}

func runHeadless(
	ctx context.Context,
	cfg config.AgentConfig,
	opts options,
	prompt string,
	stdout, stderr io.Writer,
) error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	if real, err := filepath.EvalSymlinks(cwd); err == nil && real != "" {
		cwd = real
	}

	if !opts.quiet {
		if len(cfg.IgnoredProjectFields) > 0 {
			fmt.Fprintf(stderr, "warning: ignored repo config [%s]; configure in global config\n",
				strings.Join(cfg.IgnoredProjectFields, ", "))
		}
		if len(cfg.UntrustedMCPServers) > 0 {
			fmt.Fprintf(stderr, "warning: skipping untrusted project MCP server(s): %s\n",
				strings.Join(cfg.UntrustedMCPServers, ", "))
		}
	}

	var session *memory.Session
	if !opts.noSession {
		sessions, err := memory.NewProjectSessionManager(configDir, cwd)
		if err != nil {
			return err
		}
		defer func() { _ = sessions.Close() }()

		session, err = openSession(sessions, cwd, opts)
		if err != nil {
			return err
		}
	}

	loop, err := core.NewAgentLoopInDir(cfg.Models[cfg.Selected], cfg.System, session, cwd, cfg.Sandbox)
	if err != nil {
		return err
	}
	defer func() { _ = loop.Close() }()

	if session == nil {
		if ltm, err := memory.NewProjectLongTermStore(configDir, cwd); err == nil {
			loop.WithMemory(ltm)
		} else if !opts.quiet {
			fmt.Fprintf(stderr, "warning: persistent memory unavailable: %v\n", err)
		}
	}

	if !opts.noMCP && len(cfg.MCP.Servers) > 0 {
		mcpMgr := mcpclient.NewManager(cwd, cfg.MCP)
		mcpMgr.SetApprover(func(context.Context, string, string, json.RawMessage) (bool, error) {
			if opts.allowMCP {
				return true, nil
			}
			return false, errors.New("requires approval; re-run with --allow-mcp or set require_approval = \"never\"")
		})
		mcpMgr.Start()
		defer func() { _ = mcpMgr.Close() }()
		loop.WithMCP(mcpMgr)
	}

	writer := newEventWriter(opts.output == "jsonl", opts.quiet, session, stdout, stderr)
	ch, err := loop.Run(ctx, prompt)
	if err != nil {
		writer.finish(err)
		return err
	}

	var runErr error
	done := false
	for ev := range ch {
		writer.handle(ev)
		switch e := ev.(type) {
		case core.AgentEventError:
			if e.Error != nil {
				runErr = e.Error
			} else {
				runErr = errors.New("unknown agent error")
			}
		case core.AgentEventDone:
			done = true
		}
	}

	if runErr == nil && !done {
		if runErr = ctx.Err(); runErr == nil {
			runErr = errors.New("agent stream ended unexpectedly")
		}
	}
	writer.finish(runErr)
	return runErr
}

func isValidSessionID(id string) bool {
	return id != "." && id != ".." &&
		filepath.Base(id) == id &&
		!strings.ContainsAny(id, "/\\\x00")
}

func openSession(sessions *memory.SessionManager, cwd string, opts options) (*memory.Session, error) {
	if opts.sessionID != "" {
		sessDir, err := memory.ProjectSessionDir(configDir, cwd)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(filepath.Join(sessDir, opts.sessionID+".jsonl"))
		if err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("session %q not found", opts.sessionID)
		}
		return sessions.Open(opts.sessionID)
	}
	if opts.continueLast {
		list, err := sessions.List()
		if err != nil {
			return nil, fmt.Errorf("list sessions: %w", err)
		}
		if len(list) == 0 {
			return nil, errors.New("no previous sessions found for this project")
		}
		return sessions.Open(list[0].ID)
	}
	return sessions.Create()
}

func resolvePrompt(args []string, stdin io.Reader, tty bool) (string, error) {
	argPrompt := strings.TrimSpace(strings.Join(args, " "))
	var piped string
	if !tty {
		data, err := io.ReadAll(io.LimitReader(stdin, maxPromptBytes+1))
		if err != nil {
			return "", fmt.Errorf("read stdin: %w", err)
		}
		if len(data) > maxPromptBytes {
			return "", fmt.Errorf("stdin prompt exceeds %d byte limit", maxPromptBytes)
		}
		piped = strings.TrimSpace(string(data))
	}

	switch {
	case argPrompt != "" && piped != "":
		return argPrompt + "\n\n" + piped, nil
	case argPrompt != "":
		return argPrompt, nil
	case piped != "":
		return piped, nil
	default:
		return "", errors.New("empty prompt; pass prompt arguments or pipe stdin")
	}
}

func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

type jsonEvent struct {
	Type    string `json:"type"`
	Text    string `json:"text,omitempty"`
	ID      string `json:"id,omitempty"`
	Tool    string `json:"tool,omitempty"`
	MainArg string `json:"main_arg,omitempty"`
	Error   bool   `json:"error,omitempty"`
	Message string `json:"message,omitempty"`
	Tokens  int    `json:"tokens,omitempty"`
	Session string `json:"session,omitempty"`
}

type eventWriter struct {
	jsonl        bool
	quiet        bool
	sessionID    string
	stdout       io.Writer
	stderr       io.Writer
	enc          *json.Encoder
	inReasoning  bool
	reasonEndsNL bool
	wroteText    bool
	endsWithNL   bool
	emittedErr   bool
}

func newEventWriter(jsonl, quiet bool, session *memory.Session, stdout, stderr io.Writer) *eventWriter {
	w := &eventWriter{
		jsonl:  jsonl,
		quiet:  quiet,
		stdout: stdout,
		stderr: stderr,
	}
	if session != nil {
		w.sessionID = session.ID
	}
	if jsonl {
		w.enc = json.NewEncoder(stdout)
		w.enc.SetEscapeHTML(false)
		if w.sessionID != "" {
			_ = w.enc.Encode(jsonEvent{Type: "session", Session: w.sessionID})
		}
	}
	return w
}

func (w *eventWriter) handle(ev core.AgentEvent) {
	if w.jsonl {
		switch e := ev.(type) {
		case core.AgentEventResponseChunk:
			_ = w.enc.Encode(jsonEvent{Type: "text", Text: e.Chunk})
		case core.AgentEventReasoningChunk:
			_ = w.enc.Encode(jsonEvent{Type: "reasoning", Text: e.Chunk})
		case core.AgentEventToolCallStart:
			_ = w.enc.Encode(jsonEvent{Type: "tool_start", ID: e.Call.ID, Tool: e.Call.Name})
		case core.AgentEventToolResult:
			_ = w.enc.Encode(jsonEvent{
				Type:    "tool_result",
				ID:      e.Call.ID,
				Tool:    e.Call.Name,
				MainArg: e.Result.MainArg,
				Text:    e.Result.Content,
				Error:   e.Result.Error,
			})
		case core.AgentEventStatus:
			_ = w.enc.Encode(jsonEvent{Type: "status", Message: e.Message})
		case core.AgentEventDone:
			_ = w.enc.Encode(jsonEvent{Type: "done", Tokens: e.TokenCount, Session: w.sessionID})
		case core.AgentEventError:
			msg := "unknown agent error"
			if e.Error != nil {
				msg = e.Error.Error()
			}
			w.emittedErr = true
			_ = w.enc.Encode(jsonEvent{Type: "error", Message: msg})
		}
		return
	}

	switch e := ev.(type) {
	case core.AgentEventResponseChunk:
		w.endReasoning()
		if e.Chunk != "" {
			w.wroteText = true
			w.endsWithNL = strings.HasSuffix(e.Chunk, "\n")
			_, _ = io.WriteString(w.stdout, e.Chunk)
		}
	case core.AgentEventReasoningChunk:
		if !w.quiet && e.Chunk != "" {
			if !w.inReasoning {
				_, _ = io.WriteString(w.stderr, "[thinking] ")
				w.inReasoning = true
			}
			w.reasonEndsNL = strings.HasSuffix(e.Chunk, "\n")
			_, _ = io.WriteString(w.stderr, e.Chunk)
		}
	case core.AgentEventToolResult:
		if !w.quiet {
			w.endReasoning()
			name := e.Call.Name
			if name == "" {
				name = "tool"
			}
			label := name
			if arg := clampText(strings.Join(strings.Fields(e.Result.MainArg), " "), 80); arg != "" {
				label = fmt.Sprintf("%s(%s)", name, arg)
			}
			if e.Result.Error {
				if msg := firstErrorLine(e.Result.Content); msg != "" {
					fmt.Fprintf(w.stderr, "! %s — %s\n", label, msg)
				} else {
					fmt.Fprintf(w.stderr, "! %s\n", label)
				}
			} else {
				fmt.Fprintf(w.stderr, "• %s\n", label)
			}
		}
	case core.AgentEventStatus:
		if !w.quiet {
			w.endReasoning()
			fmt.Fprintln(w.stderr, e.Message)
		}
	case core.AgentEventDone:
		w.endReasoning()
	}
}

func (w *eventWriter) endReasoning() {
	if w.inReasoning {
		if !w.reasonEndsNL {
			_, _ = io.WriteString(w.stderr, "\n")
		}
		w.inReasoning = false
		w.reasonEndsNL = false
	}
}

func (w *eventWriter) finish(err error) {
	if w.jsonl {
		if err != nil && !w.emittedErr {
			_ = w.enc.Encode(jsonEvent{Type: "error", Message: err.Error()})
		}
		return
	}
	w.endReasoning()
	if w.wroteText && !w.endsWithNL {
		_, _ = io.WriteString(w.stdout, "\n")
	}
}

func firstErrorLine(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 6 && strings.EqualFold(s[:6], "error:") {
		s = strings.TrimSpace(s[6:])
	}
	if line, _, ok := strings.Cut(s, "\n"); ok {
		s = strings.TrimSpace(line)
	}
	return clampText(s, 120)
}

func clampText(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := max(0, maxBytes-3)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}
