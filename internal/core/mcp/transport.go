package mcp

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pragmaticcs/cawder/internal/core/config"
)

const (
	maxMCPFrameBytes      = 4 * 1024 * 1024 // 4 MiB line/SSE event cap
	maxHTTPJSONRespBytes  = 8 * 1024 * 1024 // 8 MiB non-SSE response cap
	maxConnectRedirectHop = 2
)

var bracedEnvRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

var blockedChildEnvKeys = map[string]bool{
	"LD_PRELOAD":            true,
	"LD_LIBRARY_PATH":       true,
	"LD_AUDIT":              true,
	"DYLD_INSERT_LIBRARIES": true,
	"DYLD_LIBRARY_PATH":     true,
	"DYLD_FRAMEWORK_PATH":   true,
	"BASH_ENV":              true,
	"ENV":                   true,
	"IFS":                   true,
	"CDPATH":                true,
	"ZDOTDIR":               true,
}

type attemptCtrl struct {
	shouldContinue func() bool
	registerCancel func(context.CancelFunc)
}

func connectTransport(
	lifeCtx context.Context,
	client *sdk.Client,
	workDir string,
	cfg config.MCPServerConfig,
	startupTimeout time.Duration,
	ctrl attemptCtrl,
) (*sdk.ClientSession, context.CancelFunc, error) {
	if ctrl.shouldContinue != nil && !ctrl.shouldContinue() {
		return nil, nil, context.Canceled
	}

	mode := strings.ToLower(strings.TrimSpace(cfg.Transport))
	if mode == "" {
		if cfg.URL != "" {
			mode = "auto"
		} else {
			mode = "stdio"
		}
	}

	register := func(cancel context.CancelFunc) {
		if ctrl.registerCancel != nil {
			ctrl.registerCancel(cancel)
		}
	}

	switch mode {
	case "stdio":
		bin, err := validateCommand(cfg.Command)
		if err != nil {
			return nil, nil, err
		}
		cwd, err := resolveSafeCwd(workDir, cfg.Cwd)
		if err != nil {
			return nil, nil, err
		}
		env, err := buildCleanEnv(cfg.PassEnv, cfg.Env)
		if err != nil {
			return nil, nil, err
		}

		sessCtx, cancelSess := context.WithCancel(lifeCtx)
		register(cancelSess)
		if ctrl.shouldContinue != nil && !ctrl.shouldContinue() {
			cancelSess()
			return nil, nil, context.Canceled
		}

		cmd := exec.CommandContext(sessCtx, bin, cfg.Args...)
		cmd.Dir = cwd
		cmd.Env = env
		stderr := &tailRingBuffer{limit: 4096}
		cmd.Stderr = stderr
		configureChildProcess(cmd)

		t := &sdk.CommandTransport{
			Command:           cmd,
			TerminateDuration: 2 * time.Second,
			MaxLineLength:     maxMCPFrameBytes,
		}
		sess, err := connectWithHandshakeTimeout(sessCtx, cancelSess, client, t, startupTimeout)
		if err != nil {
			cancelSess()
			if tail := strings.TrimSpace(stripTerminalEscapes(stderr.String(), false)); tail != "" {
				return nil, nil, fmt.Errorf("%w (stderr: %s)", err, tail)
			}
			return nil, nil, err
		}
		return sess, cancelSess, nil

	case "http", "sse", "auto":
		target, err := validateEndpointURL(cfg.URL, cfg.Headers, cfg.AllowInsecureHTTP)
		if err != nil {
			return nil, nil, err
		}
		httpClient, err := newHardenedHTTPClient(target, cfg.Headers, cfg.AllowPrivateNetwork, cfg.AllowInsecureHTTP)
		if err != nil {
			return nil, nil, err
		}

		tryStreamable := func() (*sdk.ClientSession, context.CancelFunc, error) {
			if ctrl.shouldContinue != nil && !ctrl.shouldContinue() {
				return nil, nil, context.Canceled
			}
			sessCtx, cancelSess := context.WithCancel(lifeCtx)
			register(cancelSess)
			t := &sdk.StreamableClientTransport{
				Endpoint:             target.String(),
				HTTPClient:           httpClient,
				DisableStandaloneSSE: true,
				MaxEventSize:         maxMCPFrameBytes,
			}
			sess, err := connectWithHandshakeTimeout(sessCtx, cancelSess, client, t, startupTimeout)
			if err != nil {
				cancelSess()
				return nil, nil, err
			}
			return sess, cancelSess, nil
		}
		trySSE := func() (*sdk.ClientSession, context.CancelFunc, error) {
			if ctrl.shouldContinue != nil && !ctrl.shouldContinue() {
				return nil, nil, context.Canceled
			}
			sessCtx, cancelSess := context.WithCancel(lifeCtx)
			register(cancelSess)
			t := &sdk.SSEClientTransport{
				Endpoint:     target.String(),
				HTTPClient:   httpClient,
				MaxEventSize: maxMCPFrameBytes,
			}
			sess, err := connectWithHandshakeTimeout(sessCtx, cancelSess, client, t, startupTimeout)
			if err != nil {
				cancelSess()
				return nil, nil, err
			}
			return sess, cancelSess, nil
		}

		switch mode {
		case "http":
			return tryStreamable()
		case "sse":
			return trySSE()
		default:
			sess, cancelSess, err := tryStreamable()
			if err == nil {
				return sess, cancelSess, nil
			}
			if ctrl.shouldContinue != nil && !ctrl.shouldContinue() {
				return nil, nil, context.Canceled
			}
			sess2, cancelSess2, err2 := trySSE()
			if err2 == nil {
				return sess2, cancelSess2, nil
			}
			return nil, nil, fmt.Errorf("streamable (%v); sse (%v)", err, err2)
		}

	default:
		return nil, nil, fmt.Errorf("unsupported mcp transport %q", cfg.Transport)
	}
}

func connectWithHandshakeTimeout(
	sessCtx context.Context,
	cancelSess context.CancelFunc,
	client *sdk.Client,
	t sdk.Transport,
	timeout time.Duration,
) (*sdk.ClientSession, error) {
	type res struct {
		sess *sdk.ClientSession
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		sess, err := client.Connect(sessCtx, t, nil)
		ch <- res{sess, err}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case r := <-ch:
		return r.sess, r.err
	case <-timer.C:
		cancelSess()
		go func() {
			if r := <-ch; r.sess != nil {
				_ = r.sess.Close()
			}
		}()
		return nil, fmt.Errorf("connect timed out after %s", timeout)
	}
}

func validateCommand(raw string) (string, error) {
	cmd := strings.TrimSpace(raw)
	if cmd == "" {
		return "", errors.New("stdio transport requires command")
	}
	if strings.ContainsRune(cmd, 0) {
		return "", errors.New("command contains null byte")
	}
	if filepath.IsAbs(cmd) {
		return filepath.Clean(cmd), nil
	}
	if strings.ContainsAny(cmd, `/\`) {
		return "", fmt.Errorf("refusing relative command path %q (use an absolute path or binary name in PATH)", cmd)
	}
	return exec.LookPath(cmd)
}

func resolveSafeCwd(workDir, override string) (string, error) {
	realWork, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		realWork = filepath.Clean(workDir)
	}
	if override == "" {
		return realWork, nil
	}
	candidate := override
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(realWork, candidate)
	}
	realCand, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Errorf("invalid mcp cwd %q: %w", override, err)
	}
	rel, err := filepath.Rel(realWork, realCand)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("mcp cwd %q resolves outside workspace %s", override, realWork)
	}
	info, err := os.Stat(realCand)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("mcp cwd %q is not a directory", override)
	}
	return realCand, nil
}

func expandStrictEnv(val string) (string, error) {
	var missing []string
	out := bracedEnvRe.ReplaceAllStringFunc(val, func(match string) string {
		name := match[2 : len(match)-1]
		v, ok := os.LookupEnv(name)
		if !ok {
			missing = append(missing, name)
			return ""
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("missing referenced environment variable(s): %s", strings.Join(missing, ", "))
	}
	if strings.ContainsRune(out, 0) {
		return "", errors.New("expanded value contains null byte")
	}
	return out, nil
}

func buildCleanEnv(passEnv []string, extra map[string]string) ([]string, error) {
	baseKeys := []string{
		"PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "TEMP", "TMP",
		"LANG", "LC_ALL", "LC_CTYPE",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
		"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME",
	}
	if runtime.GOOS == "windows" {
		baseKeys = append(baseKeys, "SystemRoot", "ComSpec", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "PATHEXT")
	}

	envMap := make(map[string]string, len(baseKeys)+len(passEnv)+len(extra))
	for _, k := range baseKeys {
		if v, ok := os.LookupEnv(k); ok {
			envMap[k] = v
		}
	}
	for _, k := range passEnv {
		if blockedChildEnvKeys[strings.ToUpper(k)] {
			return nil, fmt.Errorf("refusing dangerous env var %q in pass_env", k)
		}
		if v, ok := os.LookupEnv(k); ok {
			envMap[k] = v
		}
	}
	for k, raw := range extra {
		if k == "" || strings.ContainsAny(k, "=\x00\r\n") {
			return nil, fmt.Errorf("invalid env key %q", k)
		}
		if blockedChildEnvKeys[strings.ToUpper(k)] {
			return nil, fmt.Errorf("refusing dangerous env var %q in mcp env", k)
		}
		v, err := expandStrictEnv(raw)
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", k, err)
		}
		envMap[k] = v
	}

	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out, nil
}

func validateEndpointURL(raw string, headers map[string]string, allowInsecure bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid mcp url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, fmt.Errorf("unsupported mcp url scheme %q (want https or http)", u.Scheme)
	}
	if u.Host == "" || u.User != nil {
		return nil, errors.New("mcp url must have a host and must not embed userinfo")
	}
	u.Scheme = scheme
	u.Fragment = ""

	if scheme == "http" && !isLoopbackHostname(u.Hostname()) && !allowInsecure {
		if len(headers) > 0 {
			return nil, fmt.Errorf("refusing to send headers over cleartext http:// to non-loopback host %q (use https:// or set allow_insecure_http = true)", u.Hostname())
		}
		return nil, fmt.Errorf("refusing cleartext http:// to non-loopback host %q (use https:// or set allow_insecure_http = true)", u.Hostname())
	}
	return u, nil
}

func isLoopbackHostname(host string) bool {
	h := strings.Trim(strings.ToLower(host), "[]")
	if h == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.Unmap().IsLoopback()
}

func newHardenedHTTPClient(
	target *url.URL,
	rawHeaders map[string]string,
	allowPrivateNet bool,
	allowInsecure bool,
) (*http.Client, error) {
	expanded := make(map[string]string, len(rawHeaders))
	for k, v := range rawHeaders {
		if k == "" || strings.ContainsAny(k, ":\r\n\x00") {
			return nil, fmt.Errorf("invalid mcp header name %q", k)
		}
		ev, err := expandStrictEnv(v)
		if err != nil {
			return nil, fmt.Errorf("header %s: %w", k, err)
		}
		if strings.ContainsAny(ev, "\r\n\x00") {
			return nil, fmt.Errorf("header %s contains invalid control characters", k)
		}
		expanded[k] = ev
	}

	targetLoopback := isLoopbackHostname(target.Hostname())
	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(network, address string, c syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return err
			}
			ip = ip.Unmap()
			if ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
				return fmt.Errorf("blocked mcp dial to restricted ip %s", ip)
			}
			if ip.IsLoopback() {
				if !targetLoopback {
					return fmt.Errorf("blocked SSRF dial to loopback ip %s from host %q", ip, target.Hostname())
				}
				return nil
			}
			if ip.IsPrivate() && !allowPrivateNet {
				return fmt.Errorf("blocked dial to private ip %s (set allow_private_network = true if intentional)", ip)
			}
			return nil
		},
	}

	baseRT := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}

	return &http.Client{
		Transport: &guardedHeaderTransport{
			base:    baseRT,
			scheme:  target.Scheme,
			host:    strings.ToLower(target.Host),
			headers: expanded,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxConnectRedirectHop {
				return errors.New("stopped after too many redirects")
			}
			if !strings.EqualFold(req.URL.Host, target.Host) {
				return fmt.Errorf("blocked cross-host redirect to %q", req.URL.Host)
			}
			if target.Scheme == "https" && !strings.EqualFold(req.URL.Scheme, "https") {
				return errors.New("blocked https-to-http redirect downgrade")
			}
			if !allowInsecure && !strings.EqualFold(req.URL.Scheme, "https") && !isLoopbackHostname(req.URL.Hostname()) {
				return errors.New("blocked redirect to cleartext http")
			}
			return nil
		},
	}, nil
}

type guardedHeaderTransport struct {
	base    http.RoundTripper
	scheme  string
	host    string
	headers map[string]string
}

func (t *guardedHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	sameHost := strings.EqualFold(clone.URL.Host, t.host)
	safeScheme := strings.EqualFold(clone.URL.Scheme, t.scheme) ||
		(t.scheme == "http" && strings.EqualFold(clone.URL.Scheme, "https"))
	if sameHost && safeScheme {
		for k, v := range t.headers {
			clone.Header.Set(k, v)
		}
	}

	resp, err := t.base.RoundTrip(clone)
	if err != nil {
		return nil, err
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(ct, "text/event-stream") && resp.Body != nil {
		resp.Body = &cappedReadCloser{
			rc:    resp.Body,
			limit: maxHTTPJSONRespBytes,
		}
	}
	return resp, nil
}

type cappedReadCloser struct {
	rc    io.ReadCloser
	read  int64
	limit int64
}

func (c *cappedReadCloser) Read(p []byte) (int, error) {
	rem := c.limit - c.read
	if rem <= 0 {
		var probe [1]byte
		n, err := c.rc.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("mcp HTTP response exceeded %d bytes", c.limit)
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := c.rc.Read(p)
	c.read += int64(n)
	return n, err
}

func (c *cappedReadCloser) Close() error { return c.rc.Close() }

type tailRingBuffer struct {
	mu    sync.Mutex
	limit int
	buf   bytes.Buffer
}

func (b *tailRingBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.limit {
		b.buf.Reset()
		b.buf.Write(p[len(p)-b.limit:])
		return len(p), nil
	}
	if b.buf.Len()+len(p) > b.limit {
		b.buf.Next(b.buf.Len() + len(p) - b.limit)
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *tailRingBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
