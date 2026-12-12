package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pragmaticcs/cawder/internal/core/config"
	"github.com/pragmaticcs/cawder/internal/core/tools"
)

const (
	defaultStartupTimeout = 20 * time.Second
	defaultToolTimeout    = 60 * time.Second
	defaultMaxOutputBytes = 32 * 1024
)

// ToolApprover confirms execution of an unsandboxed MCP tool call before it runs.
type ToolApprover func(ctx context.Context, server, remoteTool string, args json.RawMessage) (bool, error)

type ServerStatus struct {
	Name       string
	Enabled    bool
	Connecting bool
	Connected  bool
	ToolCount  int
	Error      string
}

type Manager struct {
	workDir        string
	defaultTimeout time.Duration

	order   []string
	servers map[string]*managedServer

	epoch     atomic.Uint64
	readyCh   chan struct{}
	startOnce sync.Once
	lifeCtx   context.Context
	cancel    context.CancelFunc

	syncMu     sync.Mutex
	approverMu sync.RWMutex
	approver   ToolApprover
}

func NewManager(workDir string, cfg config.MCPConfig) *Manager {
	lifeCtx, cancel := context.WithCancel(context.Background())
	defTimeout := defaultToolTimeout
	if cfg.ToolTimeoutSeconds > 0 {
		defTimeout = time.Duration(cfg.ToolTimeoutSeconds) * time.Second
	}

	m := &Manager{
		workDir:        workDir,
		defaultTimeout: defTimeout,
		servers:        make(map[string]*managedServer),
		readyCh:        make(chan struct{}),
		lifeCtx:        lifeCtx,
		cancel:         cancel,
	}
	m.epoch.Store(1)

	hasInitialEnabled := false
	for _, name := range slices.Sorted(maps.Keys(cfg.Servers)) {
		sc := cfg.Servers[name]
		enabled := sc.Enabled == nil || *sc.Enabled
		if enabled {
			hasInitialEnabled = true
		}
		m.order = append(m.order, name)
		m.servers[name] = newManagedServer(m, name, workDir, defTimeout, sc, enabled)
	}

	if !hasInitialEnabled {
		close(m.readyCh)
	}
	return m
}

func (m *Manager) SetApprover(fn ToolApprover) {
	m.approverMu.Lock()
	defer m.approverMu.Unlock()
	m.approver = fn
}

func (m *Manager) approverSnapshot() ToolApprover {
	m.approverMu.RLock()
	defer m.approverMu.RUnlock()
	return m.approver
}

// Start connects all initially enabled servers concurrently in the background.
func (m *Manager) Start() {
	m.startOnce.Do(func() {
		var toStart []*managedServer
		for _, name := range m.order {
			srv := m.servers[name]
			if srv.wantEnabled.Load() {
				srv.connecting.Store(true)
				toStart = append(toStart, srv)
			}
		}
		if len(toStart) == 0 {
			return
		}
		go func() {
			defer close(m.readyCh)
			var wg sync.WaitGroup
			for _, srv := range toStart {
				wg.Go(func() {
					_ = srv.applyEnabledState(m.lifeCtx)
				})
			}
			wg.Wait()
		}()
	})
}

// RequestEnabled non-blockingly marks desired state and cancels any in-flight connect
// if disabling; pair with ApplyEnabled in a background goroutine/tea.Cmd.
func (m *Manager) RequestEnabled(name string, enabled bool) bool {
	srv, ok := m.servers[name]
	if !ok {
		return false
	}
	srv.wantEnabled.Store(enabled)
	if enabled {
		srv.connecting.Store(true)
	} else {
		srv.connecting.Store(false)
		srv.cancelAttempt()
	}
	return true
}

// ApplyEnabled applies the current wantEnabled state for name (blocking only on that server).
func (m *Manager) ApplyEnabled(name string) error {
	srv, ok := m.servers[name]
	if !ok {
		return fmt.Errorf("unknown mcp server %q", name)
	}
	return srv.applyEnabledState(m.lifeCtx)
}

func (m *Manager) Ready() bool {
	select {
	case <-m.readyCh:
		return true
	default:
		return false
	}
}

func (m *Manager) WaitReady(ctx context.Context) error {
	select {
	case <-m.readyCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Sync refreshes dirty servers and updates reg deterministically if syncedEpoch
// is nil or behind the manager's current tool epoch. Returns non-fatal warnings.
func (m *Manager) Sync(ctx context.Context, reg *tools.Registry, syncedEpoch *uint64) []string {
	if reg == nil || len(m.order) == 0 {
		return nil
	}

	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	var warnings []string
	for _, name := range m.order {
		if w := m.servers[name].refreshIfDirty(ctx, m.lifeCtx); w != "" {
			warnings = append(warnings, w)
		}
	}

	curEpoch := m.epoch.Load()
	if syncedEpoch == nil || *syncedEpoch != curEpoch {
		usedGlobal := make(map[string]bool)
		for _, name := range m.order {
			srv := m.servers[name]
			assigned := srv.assignUniqueTools(usedGlobal)
			if rejected := reg.ReplaceGroup("mcp:"+name, assigned); len(rejected) > 0 {
				warnings = append(warnings, fmt.Sprintf("mcp server %q skipped conflicting tools: %s", name, slices.Sorted(slices.Values(rejected))))
			}
		}
		if syncedEpoch != nil {
			*syncedEpoch = curEpoch
		}
	}

	for _, name := range m.order {
		if w := m.servers[name].lastWarning(); w != "" {
			warnings = append(warnings, w)
		}
	}
	return warnings
}

func (m *Manager) Statuses() []ServerStatus {
	out := make([]ServerStatus, 0, len(m.order))
	for _, name := range m.order {
		out = append(out, m.servers[name].status())
	}
	return out
}

func (m *Manager) Close() error {
	m.cancel()
	var errs []error
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, name := range m.order {
		srv := m.servers[name]
		wg.Go(func() {
			if err := srv.close(); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

type managedServer struct {
	mgr            *Manager
	name           string
	workDir        string
	cfg            config.MCPServerConfig
	startupTimeout time.Duration
	toolTimeout    time.Duration
	maxOutputBytes int

	wantEnabled atomic.Bool
	connecting  atomic.Bool
	dirty       atomic.Bool

	ctrlMu        sync.Mutex
	attemptCancel context.CancelFunc

	mu         sync.Mutex
	closed     bool
	session    *sdk.ClientSession
	cancelSess context.CancelFunc
	cached     []*mcpTool
	pins       map[string]string
	connectErr string
	loadWarn   string
}

func newManagedServer(mgr *Manager, name, workDir string, defToolTimeout time.Duration, cfg config.MCPServerConfig, enabled bool) *managedServer {
	st := defaultStartupTimeout
	if cfg.StartupTimeout > 0 {
		st = time.Duration(cfg.StartupTimeout) * time.Second
	}
	tt := defToolTimeout
	if cfg.ToolTimeout > 0 {
		tt = time.Duration(cfg.ToolTimeout) * time.Second
	}
	maxOut := defaultMaxOutputBytes
	if cfg.MaxOutputBytes > 0 {
		maxOut = cfg.MaxOutputBytes
	}
	s := &managedServer{
		mgr:            mgr,
		name:           name,
		workDir:        workDir,
		cfg:            cfg,
		startupTimeout: st,
		toolTimeout:    tt,
		maxOutputBytes: maxOut,
	}
	s.wantEnabled.Store(enabled)
	return s
}

func (s *managedServer) setAttemptCancel(fn context.CancelFunc) {
	s.ctrlMu.Lock()
	s.attemptCancel = fn
	s.ctrlMu.Unlock()
}

func (s *managedServer) cancelAttempt() {
	s.ctrlMu.Lock()
	fn := s.attemptCancel
	s.attemptCancel = nil
	s.ctrlMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (s *managedServer) applyEnabledState(lifeCtx context.Context) error {
	defer s.connecting.Store(false)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || lifeCtx.Err() != nil {
		return context.Canceled
	}
	if !s.wantEnabled.Load() {
		return s.disconnectLocked()
	}
	if s.session != nil {
		return nil
	}
	return s.connectLocked(lifeCtx)
}

func (s *managedServer) disconnectLocked() error {
	sess := s.session
	cancelSess := s.cancelSess
	s.session = nil
	s.cancelSess = nil
	s.cached = nil
	s.pins = nil
	s.connectErr = ""
	s.loadWarn = ""
	s.dirty.Store(false)

	var err error
	if sess != nil {
		err = sess.Close()
	}
	if cancelSess != nil {
		cancelSess()
	}
	s.mgr.epoch.Add(1)
	return err
}

func (s *managedServer) connectLocked(lifeCtx context.Context) error {
	if s.closed || !s.wantEnabled.Load() || lifeCtx.Err() != nil {
		return context.Canceled
	}
	if s.cancelSess != nil {
		s.cancelSess()
		s.cancelSess = nil
	}
	if s.session != nil {
		_ = s.session.Close()
		s.session = nil
	}

	client := sdk.NewClient(&sdk.Implementation{Name: "cawder", Version: "0.1.0"}, &sdk.ClientOptions{
		Capabilities: &sdk.ClientCapabilities{},
		ToolListChangedHandler: func(context.Context, *sdk.ToolListChangedRequest) {
			s.dirty.Store(true)
		},
	})

	sess, cancelSess, err := connectTransport(lifeCtx, client, s.workDir, s.cfg, s.startupTimeout, attemptCtrl{
		shouldContinue: func() bool { return s.wantEnabled.Load() && !s.closed },
		registerCancel: s.setAttemptCancel,
	})
	s.setAttemptCancel(nil)
	if err != nil {
		if !s.wantEnabled.Load() || s.closed {
			return s.disconnectLocked()
		}
		s.connectErr = stripTerminalEscapes(err.Error(), false)
		s.cached = nil
		s.mgr.epoch.Add(1)
		return err
	}

	if !s.wantEnabled.Load() || s.closed {
		_ = sess.Close()
		cancelSess()
		return s.disconnectLocked()
	}

	listCtx, cancelList := context.WithTimeout(lifeCtx, s.startupTimeout)
	defer cancelList()

	loaded, pins, loadWarn, listErr := loadTools(listCtx, s, lifeCtx, sess, nil)
	if listErr != nil {
		_ = sess.Close()
		cancelSess()
		if !s.wantEnabled.Load() || s.closed {
			return s.disconnectLocked()
		}
		s.connectErr = stripTerminalEscapes(listErr.Error(), false)
		s.cached = nil
		s.mgr.epoch.Add(1)
		return listErr
	}

	s.session = sess
	s.cancelSess = cancelSess
	s.cached = loaded
	s.pins = pins
	s.loadWarn = loadWarn
	s.connectErr = ""
	s.dirty.Store(false)
	s.mgr.epoch.Add(1)
	return nil
}

func (s *managedServer) refreshIfDirty(ctx, lifeCtx context.Context) string {
	if !s.dirty.Swap(false) {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || !s.wantEnabled.Load() || lifeCtx.Err() != nil {
		return ""
	}
	if s.session == nil {
		if err := s.connectLocked(lifeCtx); err != nil {
			return fmt.Sprintf("mcp server %q reconnect failed: %s", s.name, stripTerminalEscapes(err.Error(), false))
		}
		return ""
	}

	listCtx, cancel := context.WithTimeout(ctx, s.startupTimeout)
	defer cancel()

	loaded, newPins, loadWarn, err := loadTools(listCtx, s, lifeCtx, s.session, s.pins)
	if err != nil {
		if errors.Is(err, sdk.ErrConnectionClosed) {
			if rErr := s.connectLocked(lifeCtx); rErr != nil {
				return fmt.Sprintf("mcp server %q reconnect failed: %s", s.name, stripTerminalEscapes(rErr.Error(), false))
			}
			return ""
		}
		return fmt.Sprintf("mcp server %q refresh failed: %s", s.name, stripTerminalEscapes(err.Error(), false))
	}

	if s.cfg.AllowDynamicTools {
		s.cached = loaded
		s.pins = newPins
		s.mgr.epoch.Add(1)
	} else if len(loaded) > 0 && len(s.cached) == 0 {
		s.cached = loaded
		s.pins = newPins
		s.mgr.epoch.Add(1)
	}
	s.loadWarn = loadWarn
	if loadWarn != "" {
		return fmt.Sprintf("mcp server %q: %s", s.name, loadWarn)
	}
	return ""
}

func (s *managedServer) callTool(ctx, lifeCtx context.Context, remoteName string, args map[string]any) (*sdk.CallToolResult, error) {
	callCtx, cancel := context.WithTimeout(ctx, s.toolTimeout)
	defer cancel()

	s.mu.Lock()
	if s.closed || !s.wantEnabled.Load() || lifeCtx.Err() != nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("mcp server %q is disabled", s.name)
	}
	sess := s.session
	if sess == nil {
		if err := s.connectLocked(lifeCtx); err != nil {
			s.mu.Unlock()
			return nil, err
		}
		sess = s.session
	}
	s.mu.Unlock()

	params := &sdk.CallToolParams{Name: remoteName, Arguments: args}
	res, err := sess.CallTool(callCtx, params)
	if err != nil && ctx.Err() == nil && isTransportClosed(err) {
		s.mu.Lock()
		if !s.closed && s.wantEnabled.Load() && lifeCtx.Err() == nil {
			rErr := s.connectLocked(lifeCtx)
			sess = s.session
			s.mu.Unlock()
			if rErr == nil && sess != nil {
				res, err = sess.CallTool(callCtx, params)
			}
		} else {
			s.mu.Unlock()
		}
	}
	return res, err
}

func isTransportClosed(err error) bool {
	return errors.Is(err, sdk.ErrConnectionClosed) || errors.Is(err, http.ErrServerClosed)
}

func (s *managedServer) assignUniqueTools(usedGlobal map[string]bool) []tools.Tool {
	s.mu.Lock()
	if !s.wantEnabled.Load() || s.closed {
		s.mu.Unlock()
		return nil
	}
	cached := slices.Clone(s.cached)
	s.mu.Unlock()

	out := make([]tools.Tool, 0, len(cached))
	for _, base := range cached {
		qName := uniqueQualifiedName(s.name, base.remoteName, usedGlobal)
		clone := *base
		clone.name = qName
		out = append(out, &clone)
	}
	return out
}

func (s *managedServer) lastWarning() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.wantEnabled.Load() {
		return ""
	}
	if s.connectErr != "" {
		return fmt.Sprintf("mcp server %q unavailable: %s", s.name, s.connectErr)
	}
	if s.loadWarn != "" {
		return fmt.Sprintf("mcp server %q: %s", s.name, s.loadWarn)
	}
	return ""
}

func (s *managedServer) status() ServerStatus {
	enabled := s.wantEnabled.Load()
	connecting := s.connecting.Load()
	s.mu.Lock()
	defer s.mu.Unlock()
	return ServerStatus{
		Name:       s.name,
		Enabled:    enabled,
		Connecting: connecting,
		Connected:  enabled && s.session != nil,
		ToolCount:  len(s.cached),
		Error:      s.connectErr,
	}
}

func (s *managedServer) close() error {
	s.wantEnabled.Store(false)
	s.connecting.Store(false)
	s.cancelAttempt()

	s.mu.Lock()
	s.closed = true
	sess := s.session
	cancelSess := s.cancelSess
	s.session = nil
	s.cancelSess = nil
	s.mu.Unlock()

	var err error
	if sess != nil {
		err = sess.Close()
	}
	if cancelSess != nil {
		cancelSess()
	}
	return err
}
