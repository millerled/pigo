package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/millerled/pigo/internal/config"
)

// StatusInfo describes the current browser engine state without launching anything.
type StatusInfo struct {
	Running        bool   `json:"running"`
	Mode           string `json:"mode"` // "idle" | "cdp-headless" | "cdp-headed" | "cdp-external"
	ExecutablePath string `json:"executable_path,omitempty"`
	ExecutableKind string `json:"executable_kind,omitempty"`
	ProfileDir     string `json:"profile_dir"`
	OpenTabs       int    `json:"open_tabs"`
	ActivePage     string `json:"active_page,omitempty"`
	ActiveProxy    string `json:"active_proxy,omitempty"`
	EgoBrowserPath string `json:"ego_browser_path,omitempty"`
}

// TabInfo represents an open page tab tracked by Manager.
type TabInfo struct {
	Page   string `json:"page"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	Active bool   `json:"active"`
}

// BatchStep is one atomic action executed inside Manager.Batch.
type BatchStep struct {
	Action    string `json:"action"`
	URL       string `json:"url,omitempty"`
	Page      string `json:"page,omitempty"`
	Target    string `json:"target,omitempty"`
	Value     string `json:"value,omitempty"`
	Key       string `json:"key,omitempty"`
	Direction string `json:"direction,omitempty"`
	Pixels    int    `json:"pixels,omitempty"`
	MS        int    `json:"ms,omitempty"`
	Script    string `json:"script,omitempty"`
	FullPage  bool   `json:"full_page,omitempty"`
}

// BatchRequest executes multiple steps in a single round.
type BatchRequest struct {
	Page          string      `json:"page,omitempty"`
	Headed        bool        `json:"headed,omitempty"`
	ProxyMode     string      `json:"proxy_mode,omitempty"`
	Steps         []BatchStep `json:"steps"`
	SnapshotAfter bool        `json:"snapshot_after,omitempty"`
	MaxChars      int         `json:"max_chars,omitempty"`
}

// Manager lazily owns a local Chromium CDP instance or attaches to an external CDP URL.
// Zero browser processes are started until an action actually needs one.
type Manager struct {
	mu            sync.Mutex
	cfg           config.BrowserConfig
	proxyResolver func(string) string
	cmd           *exec.Cmd
	baseURL       string
	external      bool
	headed        bool
	activeProxy   string
	lastUsed      time.Time
	pages         map[string]string // label (p1, p2...) -> targetID
	nextPageNum   int
	activePage    string
	conns         map[string]*cdpClient // targetID -> CDP WS conn
	stopReaper    chan struct{}
}

func NewManager(cfg config.BrowserConfig, proxyResolver func(string) string) *Manager {
	if proxyResolver == nil {
		proxyResolver = func(string) string { return "" }
	}
	return &Manager{
		cfg:           cfg,
		proxyResolver: proxyResolver,
		pages:         make(map[string]string),
		conns:         make(map[string]*cdpClient),
	}
}

func (m *Manager) CacheDir() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg.CacheDir != "" {
		return m.cfg.CacheDir
	}
	return os.TempDir()
}

func (m *Manager) Status() StatusInfo {
	exe, kind := DiscoverExecutable(m.cfg.ExecutablePath)
	ego := DiscoverEgoBrowser()

	m.mu.Lock()
	defer m.mu.Unlock()
	mode := "idle"
	running := m.baseURL != ""
	if running {
		if m.external {
			mode = "cdp-external"
		} else if m.headed {
			mode = "cdp-headed"
		} else {
			mode = "cdp-headless"
		}
	}
	return StatusInfo{
		Running:        running,
		Mode:           mode,
		ExecutablePath: exe,
		ExecutableKind: kind,
		ProfileDir:     m.cfg.ProfileDir,
		OpenTabs:       len(m.pages),
		ActivePage:     m.activePage,
		ActiveProxy:    m.activeProxy,
		EgoBrowserPath: ego,
	}
}

func (m *Manager) resolveProxy(mode string) string {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		mode = strings.TrimSpace(m.cfg.Proxy)
	}
	if mode == "" || strings.EqualFold(mode, "direct") || strings.EqualFold(mode, "none") {
		return ""
	}
	return strings.TrimSpace(m.proxyResolver(mode))
}

func (m *Manager) EnsureStarted(ctx context.Context, headed bool, proxyMode string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ensureStartedLocked(ctx, headed, proxyMode)
}

func (m *Manager) ensureStartedLocked(ctx context.Context, headed bool, proxyMode string) error {
	wantProxy := m.resolveProxy(proxyMode)

	if strings.TrimSpace(m.cfg.CDPURL) != "" {
		base := strings.TrimRight(strings.TrimSpace(m.cfg.CDPURL), "/")
		vCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, _, err := fetchVersion(vCtx, base)
		cancel()
		if err != nil {
			return fmt.Errorf("failed to attach external CDP %s: %w", base, err)
		}
		m.baseURL = base
		m.external = true
		m.lastUsed = time.Now()
		_ = m.syncTargetsLocked(ctx)
		return nil
	}

	if m.baseURL != "" {
		vCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		_, _, err := fetchVersion(vCtx, m.baseURL)
		cancel()
		if err == nil && m.headed == headed && m.activeProxy == wantProxy {
			m.lastUsed = time.Now()
			return nil
		}
		// Mode/proxy changed or process died: cleanly recycle using the same persistent profile.
		m.closeLocked()
	}

	exe, _ := DiscoverExecutable(m.cfg.ExecutablePath)
	if exe == "" {
		return fmt.Errorf("no local Chromium browser (Chrome/Edge/Playwright Chromium) found; install Chrome/Edge or set browser.executable_path")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("allocate CDP port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	if m.cfg.ProfileDir != "" {
		_ = os.MkdirAll(m.cfg.ProfileDir, 0o755)
	}
	if m.cfg.CacheDir != "" {
		_ = os.MkdirAll(m.cfg.CacheDir, 0o755)
	}

	args := []string{
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--remote-allow-origins=*",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-sync",
		"--disable-blink-features=AutomationControlled",
		"--window-size=1280,900",
	}
	if m.cfg.ProfileDir != "" {
		args = append(args, "--user-data-dir="+m.cfg.ProfileDir)
	}
	if !headed {
		args = append(args, "--headless=new", "--disable-gpu")
	}
	if wantProxy != "" {
		args = append(args, "--proxy-server="+wantProxy)
	}
	args = append(args, "about:blank")

	cmd := exec.Command(exe, args...)
	configureBrowserCmd(cmd, !headed)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launch browser %s: %w", exe, err)
	}

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(15 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
			return ctx.Err()
		default:
		}
		vCtx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
		_, _, err := fetchVersion(vCtx, baseURL)
		cancel()
		if err == nil {
			ready = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !ready {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		return fmt.Errorf("browser launched (%s) but CDP port %d did not respond within 15s", filepath.Base(exe), port)
	}

	m.cmd = cmd
	m.baseURL = baseURL
	m.external = false
	m.headed = headed
	m.activeProxy = wantProxy
	m.lastUsed = time.Now()
	m.pages = make(map[string]string)
	m.conns = make(map[string]*cdpClient)
	m.nextPageNum = 0
	m.activePage = ""
	_ = m.syncTargetsLocked(ctx)

	stopCh := make(chan struct{})
	m.stopReaper = stopCh
	go m.reapIdleLoop(stopCh)
	return nil
}

func (m *Manager) reapIdleLoop(stopCh chan struct{}) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			m.mu.Lock()
			if m.stopReaper != stopCh {
				m.mu.Unlock()
				return
			}
			idleLimit := time.Duration(m.cfg.IdleTimeoutSec) * time.Second
			if idleLimit <= 0 {
				idleLimit = 10 * time.Minute
			}
			if !m.external && !m.headed && m.baseURL != "" && time.Since(m.lastUsed) > idleLimit {
				m.closeLocked()
				m.mu.Unlock()
				return
			}
			m.mu.Unlock()
		}
	}
}

func (m *Manager) syncTargetsLocked(ctx context.Context) error {
	if m.baseURL == "" {
		return nil
	}
	targets, err := listTargets(ctx, m.baseURL)
	if err != nil {
		return err
	}
	alive := make(map[string]bool, len(targets))
	existingByID := make(map[string]string, len(m.pages))
	for _, t := range targets {
		alive[t.ID] = true
	}
	for label, id := range m.pages {
		if !alive[id] {
			if c, ok := m.conns[id]; ok {
				_ = c.Close()
				delete(m.conns, id)
			}
			delete(m.pages, label)
			if m.activePage == label {
				m.activePage = ""
			}
			continue
		}
		existingByID[id] = label
	}
	for _, t := range targets {
		if _, ok := existingByID[t.ID]; ok {
			continue
		}
		m.nextPageNum++
		label := fmt.Sprintf("p%d", m.nextPageNum)
		m.pages[label] = t.ID
		existingByID[t.ID] = label
		if m.activePage == "" {
			m.activePage = label
		}
	}
	if m.activePage == "" && len(m.pages) > 0 {
		for label := range m.pages {
			m.activePage = label
			break
		}
	}
	return nil
}

func (m *Manager) pageConnLocked(ctx context.Context, label string) (string, *cdpClient, error) {
	if m.baseURL == "" {
		return "", nil, fmt.Errorf("browser is not running")
	}
	_ = m.syncTargetsLocked(ctx)
	label = strings.TrimSpace(label)
	if label == "" {
		label = m.activePage
	}
	if label == "" {
		t, err := createTarget(ctx, m.baseURL, "about:blank")
		if err != nil {
			return "", nil, err
		}
		m.nextPageNum++
		label = fmt.Sprintf("p%d", m.nextPageNum)
		m.pages[label] = t.ID
		m.activePage = label
	}
	targetID, ok := m.pages[label]
	if !ok {
		return "", nil, fmt.Errorf("page %q not found", label)
	}
	if c, ok := m.conns[targetID]; ok && !c.IsClosed() {
		m.activePage = label
		m.lastUsed = time.Now()
		return label, c, nil
	}

	targets, err := listTargets(ctx, m.baseURL)
	if err != nil {
		return "", nil, err
	}
	var wsURL string
	for _, t := range targets {
		if t.ID == targetID {
			wsURL = t.WebSocketDebuggerURL
			break
		}
	}
	if wsURL == "" {
		return "", nil, fmt.Errorf("websocket debugger URL missing for page %s", label)
	}
	cli, err := dialCDP(ctx, wsURL)
	if err != nil {
		return "", nil, err
	}
	_, _ = cli.Call(ctx, "Page.enable", nil)
	_, _ = cli.Call(ctx, "Runtime.enable", nil)
	m.conns[targetID] = cli
	m.activePage = label
	m.lastUsed = time.Now()
	return label, cli, nil
}

func (m *Manager) evalJSONLocked(ctx context.Context, cli *cdpClient, expr string) (json.RawMessage, error) {
	res, err := cli.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"awaitPromise":  true,
		"returnByValue": true,
	})
	if err != nil {
		return nil, err
	}
	var env struct {
		Result struct {
			Type        string          `json:"type"`
			Value       json.RawMessage `json:"value"`
			Description string          `json:"description"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(res, &env); err != nil {
		return nil, err
	}
	if env.ExceptionDetails != nil {
		msg := env.ExceptionDetails.Text
		if env.ExceptionDetails.Exception != nil && env.ExceptionDetails.Exception.Description != "" {
			msg = env.ExceptionDetails.Exception.Description
		}
		return nil, fmt.Errorf("js exception: %s", msg)
	}
	if len(env.Result.Value) > 0 {
		return env.Result.Value, nil
	}
	if env.Result.Type == "undefined" {
		return json.RawMessage(`null`), nil
	}
	if env.Result.Description != "" {
		b, _ := json.Marshal(env.Result.Description)
		return b, nil
	}
	return json.RawMessage(`null`), nil
}

func (m *Manager) waitForLoadLocked(ctx context.Context, cli *cdpClient, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		default:
		}
		raw, err := m.evalJSONLocked(ctx, cli, `document.readyState`)
		if err == nil {
			var st string
			if json.Unmarshal(raw, &st) == nil && (st == "complete" || st == "interactive") {
				if st == "complete" {
					time.Sleep(150 * time.Millisecond)
					return
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (m *Manager) Open(ctx context.Context, targetURL, pageLabel string, headed bool, proxyMode string, newTab bool, maxChars int) (SnapshotResult, error) {
	targetURL = strings.TrimSpace(targetURL)
	if targetURL == "" {
		return SnapshotResult{}, fmt.Errorf("url must not be empty")
	}
	if !strings.Contains(targetURL, "://") && targetURL != "about:blank" {
		targetURL = "https://" + targetURL
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ensureStartedLocked(ctx, headed, proxyMode); err != nil {
		return SnapshotResult{}, err
	}
	if newTab {
		t, err := createTarget(ctx, m.baseURL, "about:blank")
		if err != nil {
			return SnapshotResult{}, err
		}
		m.nextPageNum++
		pageLabel = fmt.Sprintf("p%d", m.nextPageNum)
		m.pages[pageLabel] = t.ID
		m.activePage = pageLabel
	}
	label, cli, err := m.pageConnLocked(ctx, pageLabel)
	if err != nil {
		return SnapshotResult{}, err
	}
	if _, err := cli.Call(ctx, "Page.navigate", map[string]any{"url": targetURL}); err != nil {
		return SnapshotResult{}, err
	}
	m.waitForLoadLocked(ctx, cli, 15*time.Second)
	return m.snapshotLocked(ctx, label, cli, maxChars)
}

func (m *Manager) Snapshot(ctx context.Context, pageLabel string, maxChars int) (SnapshotResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.baseURL == "" {
		return SnapshotResult{}, fmt.Errorf("browser is not running; call browser(action=\"open\", url=...) first")
	}
	label, cli, err := m.pageConnLocked(ctx, pageLabel)
	if err != nil {
		return SnapshotResult{}, err
	}
	return m.snapshotLocked(ctx, label, cli, maxChars)
}

func (m *Manager) snapshotLocked(ctx context.Context, label string, cli *cdpClient, maxChars int) (SnapshotResult, error) {
	raw, err := m.evalJSONLocked(ctx, cli, snapshotJS(maxChars))
	if err != nil {
		return SnapshotResult{}, err
	}
	var snap SnapshotResult
	if err := json.Unmarshal(raw, &snap); err != nil {
		return SnapshotResult{}, err
	}
	snap.Page = label
	m.lastUsed = time.Now()
	return snap, nil
}

func (m *Manager) Click(ctx context.Context, pageLabel, target string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	label, cli, err := m.pageConnLocked(ctx, pageLabel)
	if err != nil {
		return "", err
	}
	raw, err := m.evalJSONLocked(ctx, cli, clickJS(target))
	if err != nil {
		return "", err
	}
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		Tag   string `json:"tag"`
		Text  string `json:"text"`
	}
	_ = json.Unmarshal(raw, &res)
	if !res.OK {
		return "", fmt.Errorf("click %s failed: %s", target, res.Error)
	}
	time.Sleep(250 * time.Millisecond)
	return fmt.Sprintf("[%s] clicked %s (%s %q)", label, target, res.Tag, res.Text), nil
}

func (m *Manager) Fill(ctx context.Context, pageLabel, target, value string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	label, cli, err := m.pageConnLocked(ctx, pageLabel)
	if err != nil {
		return "", err
	}
	raw, err := m.evalJSONLocked(ctx, cli, fillJS(target, value))
	if err != nil {
		return "", err
	}
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(raw, &res)
	if !res.OK {
		return "", fmt.Errorf("fill %s failed: %s", target, res.Error)
	}
	return fmt.Sprintf("[%s] filled %s (%d chars)", label, target, len([]rune(value))), nil
}

func (m *Manager) Select(ctx context.Context, pageLabel, target, value string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	label, cli, err := m.pageConnLocked(ctx, pageLabel)
	if err != nil {
		return "", err
	}
	raw, err := m.evalJSONLocked(ctx, cli, selectJS(target, value))
	if err != nil {
		return "", err
	}
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		Value string `json:"value"`
	}
	_ = json.Unmarshal(raw, &res)
	if !res.OK {
		return "", fmt.Errorf("select %s failed: %s", target, res.Error)
	}
	return fmt.Sprintf("[%s] selected %q on %s", label, res.Value, target), nil
}

func (m *Manager) Scroll(ctx context.Context, pageLabel, target, direction string, pixels int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	label, cli, err := m.pageConnLocked(ctx, pageLabel)
	if err != nil {
		return "", err
	}
	raw, err := m.evalJSONLocked(ctx, cli, scrollJS(target, direction, pixels))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("[%s] scrolled %s: %s", label, direction, string(raw)), nil
}

func (m *Manager) Press(ctx context.Context, pageLabel, key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	label, cli, err := m.pageConnLocked(ctx, pageLabel)
	if err != nil {
		return "", err
	}
	return m.pressLocked(ctx, label, cli, key)
}

func (m *Manager) pressLocked(ctx context.Context, label string, cli *cdpClient, key string) (string, error) {
	k := strings.TrimSpace(key)
	if k == "" {
		return "", fmt.Errorf("key must not be empty")
	}
	type keySpec struct {
		key  string
		code string
		vk   int
		text string
	}
	specs := map[string]keySpec{
		"enter":      {"Enter", "Enter", 13, "\r"},
		"tab":        {"Tab", "Tab", 9, ""},
		"escape":     {"Escape", "Escape", 27, ""},
		"esc":        {"Escape", "Escape", 27, ""},
		"backspace":  {"Backspace", "Backspace", 8, ""},
		"space":      {" ", "Space", 32, " "},
		"arrowup":    {"ArrowUp", "ArrowUp", 38, ""},
		"arrowdown":  {"ArrowDown", "ArrowDown", 40, ""},
		"arrowleft":  {"ArrowLeft", "ArrowLeft", 37, ""},
		"arrowright": {"ArrowRight", "ArrowRight", 39, ""},
		"pageup":     {"PageUp", "PageUp", 33, ""},
		"pagedown":   {"PageDown", "PageDown", 34, ""},
	}
	sp, ok := specs[strings.ToLower(k)]
	if !ok {
		runes := []rune(k)
		if len(runes) == 1 {
			sp = keySpec{key: k, text: k}
		} else {
			sp = keySpec{key: k}
		}
	}
	down := map[string]any{"type": "rawKeyDown", "key": sp.key}
	up := map[string]any{"type": "keyUp", "key": sp.key}
	if sp.code != "" {
		down["code"] = sp.code
		up["code"] = sp.code
	}
	if sp.vk > 0 {
		down["windowsVirtualKeyCode"] = sp.vk
		up["windowsVirtualKeyCode"] = sp.vk
	}
	if sp.text != "" {
		down["text"] = sp.text
		down["unmodifiedText"] = sp.text
	}
	if _, err := cli.Call(ctx, "Input.dispatchKeyEvent", down); err != nil {
		return "", err
	}
	if _, err := cli.Call(ctx, "Input.dispatchKeyEvent", up); err != nil {
		return "", err
	}
	time.Sleep(150 * time.Millisecond)
	return fmt.Sprintf("[%s] pressed %s", label, sp.key), nil
}

func (m *Manager) Wait(ctx context.Context, pageLabel, target string, ms int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	label, cli, err := m.pageConnLocked(ctx, pageLabel)
	if err != nil {
		return "", err
	}
	return m.waitLocked(ctx, label, cli, target, ms)
}

func (m *Manager) waitLocked(ctx context.Context, label string, cli *cdpClient, target string, ms int) (string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		if ms <= 0 {
			ms = 1000
		}
		if ms > 15000 {
			ms = 15000
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Duration(ms) * time.Millisecond):
		}
		return fmt.Sprintf("[%s] waited %dms", label, ms), nil
	}
	timeout := time.Duration(ms) * time.Millisecond
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if timeout > 30*time.Second {
		timeout = 30 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		raw, err := m.evalJSONLocked(ctx, cli, elementVisibleJS(target))
		if err == nil {
			var vis bool
			if json.Unmarshal(raw, &vis) == nil && vis {
				return fmt.Sprintf("[%s] element %s is visible", label, target), nil
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	return "", fmt.Errorf("[%s] timed out waiting for %s", label, target)
}

func (m *Manager) Eval(ctx context.Context, pageLabel, script string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	label, cli, err := m.pageConnLocked(ctx, pageLabel)
	if err != nil {
		return "", err
	}
	raw, err := m.evalJSONLocked(ctx, cli, script)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("[%s] %s", label, string(raw)), nil
}

func (m *Manager) Screenshot(ctx context.Context, pageLabel string, fullPage bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, cli, err := m.pageConnLocked(ctx, pageLabel)
	if err != nil {
		return "", err
	}
	return m.screenshotLocked(ctx, cli, fullPage)
}

func (m *Manager) screenshotLocked(ctx context.Context, cli *cdpClient, fullPage bool) (string, error) {
	res, err := cli.Call(ctx, "Page.captureScreenshot", map[string]any{
		"format":                "png",
		"captureBeyondViewport": fullPage,
	})
	if err != nil {
		return "", err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return "", err
	}
	pngBytes, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return "", err
	}
	dir := m.cfg.CacheDir
	if dir == "" {
		dir = os.TempDir()
	}
	_ = os.MkdirAll(dir, 0o755)
	name := fmt.Sprintf("shot_%s.png", time.Now().Format("20060102_150405_000"))
	full := filepath.Join(dir, name)
	if err := os.WriteFile(full, pngBytes, 0o644); err != nil {
		return "", err
	}
	return full, nil
}

func (m *Manager) Tabs(ctx context.Context) ([]TabInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.baseURL == "" {
		return nil, nil
	}
	if err := m.syncTargetsLocked(ctx); err != nil {
		return nil, err
	}
	targets, err := listTargets(ctx, m.baseURL)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]cdpTarget, len(targets))
	for _, t := range targets {
		byID[t.ID] = t
	}
	var out []TabInfo
	for label, id := range m.pages {
		t := byID[id]
		out = append(out, TabInfo{
			Page:   label,
			Title:  t.Title,
			URL:    t.URL,
			Active: label == m.activePage,
		})
	}
	return out, nil
}

func (m *Manager) SwitchTab(ctx context.Context, label string) (SnapshotResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.baseURL == "" {
		return SnapshotResult{}, fmt.Errorf("browser is not running")
	}
	label = strings.TrimSpace(label)
	id, ok := m.pages[label]
	if !ok {
		return SnapshotResult{}, fmt.Errorf("page %q not found", label)
	}
	_ = activateTarget(ctx, m.baseURL, id)
	m.activePage = label
	_, cli, err := m.pageConnLocked(ctx, label)
	if err != nil {
		return SnapshotResult{}, err
	}
	return m.snapshotLocked(ctx, label, cli, 4000)
}

func (m *Manager) CloseTab(ctx context.Context, label string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.baseURL == "" {
		return nil
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = m.activePage
	}
	id, ok := m.pages[label]
	if !ok {
		return fmt.Errorf("page %q not found", label)
	}
	if c, ok := m.conns[id]; ok {
		_ = c.Close()
		delete(m.conns, id)
	}
	_ = closeTarget(ctx, m.baseURL, id)
	delete(m.pages, label)
	if m.activePage == label {
		m.activePage = ""
		for l := range m.pages {
			m.activePage = l
			break
		}
	}
	return nil
}

func (m *Manager) HandOff(ctx context.Context, targetURL, pageLabel, proxyMode string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if strings.TrimSpace(targetURL) == "" && m.baseURL != "" {
		if _, cli, err := m.pageConnLocked(ctx, pageLabel); err == nil {
			if raw, err := m.evalJSONLocked(ctx, cli, `location.href`); err == nil {
				var cur string
				if json.Unmarshal(raw, &cur) == nil && cur != "" && cur != "about:blank" {
					targetURL = cur
				}
			}
		}
	}
	if strings.TrimSpace(targetURL) == "" {
		targetURL = "about:blank"
	}
	if !strings.Contains(targetURL, "://") && targetURL != "about:blank" {
		targetURL = "https://" + targetURL
	}
	if err := m.ensureStartedLocked(ctx, true, proxyMode); err != nil {
		return "", err
	}
	label, cli, err := m.pageConnLocked(ctx, pageLabel)
	if err != nil {
		return "", err
	}
	if _, err := cli.Call(ctx, "Page.navigate", map[string]any{"url": targetURL}); err != nil {
		return "", err
	}
	_, _ = cli.Call(ctx, "Page.bringToFront", nil)
	return fmt.Sprintf("已切换为可见浏览器窗口（[%s] %s，复用持久化配置 %s）。请在窗口中手动完成登录/扫码/验证后告诉我「继续」，后续操作将自动沿用该登录态。", label, targetURL, m.cfg.ProfileDir), nil
}

func (m *Manager) Batch(ctx context.Context, req BatchRequest) (string, error) {
	if len(req.Steps) == 0 {
		return "", fmt.Errorf("batch steps must not be empty")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ensureStartedLocked(ctx, req.Headed, req.ProxyMode); err != nil {
		return "", err
	}

	var logs []string
	curLabel := req.Page
	for i, st := range req.Steps {
		act := strings.ToLower(strings.TrimSpace(st.Action))
		page := st.Page
		if page == "" {
			page = curLabel
		}
		label, cli, err := m.pageConnLocked(ctx, page)
		if err != nil {
			return strings.Join(logs, "\n"), fmt.Errorf("step %d (%s): %w", i+1, act, err)
		}
		curLabel = label
		switch act {
		case "open", "goto", "navigate":
			u := strings.TrimSpace(st.URL)
			if u == "" {
				u = strings.TrimSpace(st.Value)
			}
			if !strings.Contains(u, "://") && u != "about:blank" {
				u = "https://" + u
			}
			if _, err := cli.Call(ctx, "Page.navigate", map[string]any{"url": u}); err != nil {
				return strings.Join(logs, "\n"), fmt.Errorf("step %d (open): %w", i+1, err)
			}
			m.waitForLoadLocked(ctx, cli, 15*time.Second)
			logs = append(logs, fmt.Sprintf("%d. [%s] opened %s", i+1, label, u))
		case "click":
			raw, err := m.evalJSONLocked(ctx, cli, clickJS(st.Target))
			if err != nil {
				return strings.Join(logs, "\n"), fmt.Errorf("step %d (click): %w", i+1, err)
			}
			var r struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			}
			_ = json.Unmarshal(raw, &r)
			if !r.OK {
				return strings.Join(logs, "\n"), fmt.Errorf("step %d (click %s): %s", i+1, st.Target, r.Error)
			}
			time.Sleep(200 * time.Millisecond)
			logs = append(logs, fmt.Sprintf("%d. [%s] clicked %s", i+1, label, st.Target))
		case "fill", "type":
			raw, err := m.evalJSONLocked(ctx, cli, fillJS(st.Target, st.Value))
			if err != nil {
				return strings.Join(logs, "\n"), fmt.Errorf("step %d (fill): %w", i+1, err)
			}
			var r struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			}
			_ = json.Unmarshal(raw, &r)
			if !r.OK {
				return strings.Join(logs, "\n"), fmt.Errorf("step %d (fill %s): %s", i+1, st.Target, r.Error)
			}
			logs = append(logs, fmt.Sprintf("%d. [%s] filled %s", i+1, label, st.Target))
		case "select":
			raw, err := m.evalJSONLocked(ctx, cli, selectJS(st.Target, st.Value))
			if err != nil {
				return strings.Join(logs, "\n"), fmt.Errorf("step %d (select): %w", i+1, err)
			}
			var r struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			}
			_ = json.Unmarshal(raw, &r)
			if !r.OK {
				return strings.Join(logs, "\n"), fmt.Errorf("step %d (select %s): %s", i+1, st.Target, r.Error)
			}
			logs = append(logs, fmt.Sprintf("%d. [%s] selected %q on %s", i+1, label, st.Value, st.Target))
		case "press":
			msg, err := m.pressLocked(ctx, label, cli, st.Key)
			if err != nil {
				return strings.Join(logs, "\n"), fmt.Errorf("step %d (press): %w", i+1, err)
			}
			logs = append(logs, fmt.Sprintf("%d. %s", i+1, msg))
		case "scroll":
			if _, err := m.evalJSONLocked(ctx, cli, scrollJS(st.Target, st.Direction, st.Pixels)); err != nil {
				return strings.Join(logs, "\n"), fmt.Errorf("step %d (scroll): %w", i+1, err)
			}
			logs = append(logs, fmt.Sprintf("%d. [%s] scrolled %s", i+1, label, st.Direction))
		case "wait":
			msg, err := m.waitLocked(ctx, label, cli, st.Target, st.MS)
			if err != nil {
				return strings.Join(logs, "\n"), fmt.Errorf("step %d (wait): %w", i+1, err)
			}
			logs = append(logs, fmt.Sprintf("%d. %s", i+1, msg))
		case "eval":
			raw, err := m.evalJSONLocked(ctx, cli, st.Script)
			if err != nil {
				return strings.Join(logs, "\n"), fmt.Errorf("step %d (eval): %w", i+1, err)
			}
			logs = append(logs, fmt.Sprintf("%d. [%s] eval => %s", i+1, label, string(raw)))
		case "screenshot":
			p, err := m.screenshotLocked(ctx, cli, st.FullPage)
			if err != nil {
				return strings.Join(logs, "\n"), fmt.Errorf("step %d (screenshot): %w", i+1, err)
			}
			logs = append(logs, fmt.Sprintf("%d. [%s] screenshot saved: %s", i+1, label, p))
		default:
			return strings.Join(logs, "\n"), fmt.Errorf("step %d: unknown batch action %q", i+1, act)
		}
	}

	out := strings.Join(logs, "\n")
	if req.SnapshotAfter {
		label, cli, err := m.pageConnLocked(ctx, curLabel)
		if err == nil {
			if snap, err := m.snapshotLocked(ctx, label, cli, req.MaxChars); err == nil {
				out += "\n\n" + snap.Format()
			}
		}
	}
	return out, nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeLocked()
	return nil
}

func (m *Manager) closeLocked() {
	if m.stopReaper != nil {
		close(m.stopReaper)
		m.stopReaper = nil
	}
	for id, c := range m.conns {
		_ = c.Close()
		delete(m.conns, id)
	}
	m.pages = make(map[string]string)
	m.activePage = ""
	if !m.external && m.cmd != nil && m.cmd.Process != nil {
		_ = m.cmd.Process.Kill()
		_, _ = m.cmd.Process.Wait()
	}
	m.cmd = nil
	m.baseURL = ""
	m.external = false
	m.headed = false
	m.activeProxy = ""
}
