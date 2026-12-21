package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/millerled/pigo/internal/browser"
	"github.com/millerled/pigo/internal/config"
)

func TestFileAndShellTools(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(10000)
	reg.Register(&ReadFileTool{Cwd: dir})
	reg.Register(&WriteFileTool{Cwd: dir})
	reg.Register(&EditFileTool{Cwd: dir})
	reg.Register(&ListDirTool{Cwd: dir})
	reg.Register(&GrepFilesTool{Cwd: dir})
	reg.Register(&RunCommandTool{Cwd: dir, TimeoutSec: 10})

	ctx := context.Background()

	// Write
	wArgs, _ := json.Marshal(map[string]any{"path": "sub/hello.txt", "content": "alpha\nbeta\ngamma\n"})
	if out, err := reg.Execute(ctx, "write_file", string(wArgs)); err != nil {
		t.Fatalf("write_file: %v (%s)", err, out)
	}

	// Read
	rArgs, _ := json.Marshal(map[string]any{"path": "sub/hello.txt", "start_line": 2, "end_line": 3})
	out, err := reg.Execute(ctx, "read_file", string(rArgs))
	if err != nil || !strings.Contains(out, "2: beta") {
		t.Fatalf("read_file: err=%v out=%s", err, out)
	}

	// Edit
	eArgs, _ := json.Marshal(map[string]any{"path": "sub/hello.txt", "old_text": "beta", "new_text": "BETA_2"})
	if _, err := reg.Execute(ctx, "edit_file", string(eArgs)); err != nil {
		t.Fatalf("edit_file: %v", err)
	}

	// Grep
	gArgs, _ := json.Marshal(map[string]any{"pattern": "BETA_2"})
	out, err = reg.Execute(ctx, "grep_files", string(gArgs))
	if err != nil || !strings.Contains(out, "BETA_2") {
		t.Fatalf("grep_files: err=%v out=%s", err, out)
	}

	// Shell UTF-8
	sArgs, _ := json.Marshal(map[string]any{"command": "Write-Output '你好pigo'"})
	out, err = reg.Execute(ctx, "run_command", string(sArgs))
	if err != nil || !strings.Contains(out, "你好pigo") {
		t.Fatalf("run_command: err=%v out=%s", err, out)
	}

	if _, err := os.Stat(filepath.Join(dir, "sub", "hello.txt")); err != nil {
		t.Fatalf("expected file missing: %v", err)
	}
}

func TestSwapRestartScriptUTF8BOM(t *testing.T) {
	script := buildSwapRestartScript(`D:\工作区\pigo`, `C:\Users\alice\.pigo\gateway.log`, `127.0.0.1:18790`, `test`)
	if !strings.HasPrefix(script, "\xef\xbb\xbf") {
		t.Fatalf("swap_restart.ps1 must start with UTF-8 BOM for PowerShell 5.1")
	}
	if !strings.Contains(script, `D:\工作区\pigo`) {
		t.Fatalf("expected non-ASCII path preserved in script")
	}
	guardIdx := strings.Index(script, "if (-not (Test-Path $newBin))")
	stopIdx := strings.Index(script, "Get-Process pigo -ErrorAction SilentlyContinue | Stop-Process -Force")
	if guardIdx < 0 || stopIdx < 0 || guardIdx > stopIdx {
		t.Fatalf("expected $newBin existence guard before Stop-Process")
	}
	if !strings.Contains(script, "Start-ScheduledTask -TaskName 'PiGoGateway'") {
		t.Fatalf("expected Start-ScheduledTask PiGoGateway in script")
	}
	if !strings.Contains(script, "for ($i = 0; $i -lt 30; $i++)") {
		t.Fatalf("expected 30-iteration (15s) health probe")
	}
}

type secretEchoTool struct{ text string }

func (s *secretEchoTool) Name() string        { return "echo_secret" }
func (s *secretEchoTool) Description() string { return "echo" }
func (s *secretEchoTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (s *secretEchoTool) Execute(_ context.Context, _ json.RawMessage) (string, error) {
	return s.text, nil
}

func TestSecretRedactionWarning(t *testing.T) {
	reg := NewRegistry(10000)
	reg.Register(&secretEchoTool{text: "key=sk-1234567890abcdef1234"})
	out, err := reg.Execute(context.Background(), "echo_secret", "{}")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if strings.Contains(out, "sk-1234567890abcdef1234") || !strings.Contains(out, "<redacted:sk-...>") || !strings.Contains(out, "[安全告警") {
		t.Fatalf("expected redacted output with explicit warning, got:\n%s", out)
	}

	regClean := NewRegistry(10000)
	regClean.Register(&secretEchoTool{text: "ordinary text"})
	clean, _ := regClean.Execute(context.Background(), "echo_secret", "{}")
	if strings.Contains(clean, "[安全告警") {
		t.Fatalf("clean output must not include redaction warning, got: %s", clean)
	}
}

func TestNetworkProxyAndWebFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte("<html><body><p>Hello Proxy Tool</p></body></html>"))
	}))
	defer srv.Close()

	np := NewNetworkProxyTool()
	stOut, err := np.Execute(context.Background(), json.RawMessage(`{"action":"status"}`))
	if err != nil || !strings.Contains(stOut, "本地代理状态") {
		t.Fatalf("network_proxy status failed: err=%v out=%s", err, stOut)
	}

	fArgs, _ := json.Marshal(map[string]any{"action": "fetch", "url": srv.URL, "proxy": "direct"})
	fOut, err := np.Execute(context.Background(), fArgs)
	if err != nil || !strings.Contains(fOut, "[via direct]") || !strings.Contains(fOut, "Hello Proxy Tool") {
		t.Fatalf("network_proxy fetch failed: err=%v out=%s", err, fOut)
	}

	wf := NewWebFetchTool()
	wfArgs, _ := json.Marshal(map[string]any{"url": srv.URL, "proxy": "direct"})
	wfOut, err := wf.Execute(context.Background(), wfArgs)
	if err != nil || !strings.Contains(wfOut, "Hello Proxy Tool") {
		t.Fatalf("web_fetch direct failed: err=%v out=%s", err, wfOut)
	}

	// Verify RunCommandTool accepts use_proxy cleanly
	sh := &RunCommandTool{Cwd: t.TempDir(), TimeoutSec: 10}
	shArgs, _ := json.Marshal(map[string]any{"command": "Write-Output ok", "use_proxy": true})
	shOut, err := sh.Execute(context.Background(), shArgs)
	if err != nil || !strings.Contains(shOut, "ok") || !strings.Contains(shOut, "[proxy ") {
		t.Fatalf("run_command use_proxy failed: err=%v out=%s", err, shOut)
	}
}

func TestBrowserToolStatusAndValidation(t *testing.T) {
	base := t.TempDir()
	mgr := browser.NewManager(config.BrowserConfig{
		ProfileDir: filepath.Join(base, "profile"),
		CacheDir:   filepath.Join(base, "cache"),
		Proxy:      "direct",
	}, ResolveBrowserProxy)
	defer func() { _ = mgr.Close() }()

	bt := NewBrowserTool(mgr)
	out, err := bt.Execute(context.Background(), json.RawMessage(`{"action":"status"}`))
	if err != nil {
		t.Fatalf("browser status failed: %v", err)
	}
	if !strings.Contains(out, `"mode": "idle"`) || !strings.Contains(out, `"running": false`) {
		t.Fatalf("expected idle status without launching browser, got:\n%s", out)
	}
	if _, err := bt.Execute(context.Background(), json.RawMessage(`{"action":"bogus"}`)); err == nil {
		t.Fatalf("expected error for unknown action")
	}
}
