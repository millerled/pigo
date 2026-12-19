package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// SelfRebuildTool runs go test + go build + smoke test and hot-swaps pigo.exe with automatic rollback.
type SelfRebuildTool struct {
	SourceDir string
	HomeDir   string
	WebUIAddr string
}

func (t *SelfRebuildTool) Name() string { return "self_rebuild" }
func (t *SelfRebuildTool) Description() string {
	return "Safely test, build, and hot-restart pigo after editing its Go source code (auto-rolls back on health check failure)."
}
func (t *SelfRebuildTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"reason":     map[string]any{"type": "string", "description": "Short description of the self-improvement change"},
			"rebuild_ui": map[string]any{"type": "boolean", "description": "Also rebuild pigo-ui.exe (default false)"},
		},
		"required": []string{"reason"},
	}
}

func (t *SelfRebuildTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	if runtime.GOOS != "windows" {
		return "", fmt.Errorf("self_rebuild is currently implemented for Windows")
	}
	var args struct {
		Reason    string `json:"reason"`
		RebuildUI bool   `json:"rebuild_ui"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	srcDir := t.SourceDir
	if srcDir == "" {
		if wd, err := os.Getwd(); err == nil {
			srcDir = wd
		}
	}
	if _, err := os.Stat(filepath.Join(srcDir, "go.mod")); err != nil {
		return "", fmt.Errorf("go.mod not found in %s", srcDir)
	}

	goExe, err := exec.LookPath("go")
	if err != nil {
		return "", fmt.Errorf("go binary not found in PATH")
	}

	env := append(os.Environ(), "CGO_ENABLED=0")
	if os.Getenv("GOPROXY") == "" {
		env = append(env, "GOPROXY=https://goproxy.cn,direct")
	}

	// 1. Run unit tests
	tctx, tcancel := context.WithTimeout(ctx, 120*time.Second)
	defer tcancel()
	testCmd := exec.CommandContext(tctx, goExe, "test", "./...")
	testCmd.Dir = srcDir
	testCmd.Env = env
	var testOut bytes.Buffer
	testCmd.Stdout = &testOut
	testCmd.Stderr = &testOut
	if err := testCmd.Run(); err != nil {
		return fmt.Sprintf("go test failed (aborted, live process untouched):\n%s", testOut.String()), err
	}

	// 2. Build pigo.new.exe
	newBin := filepath.Join(srcDir, "pigo.new.exe")
	buildCmd := exec.CommandContext(tctx, goExe, "build", "-ldflags=-s -w", "-o", newBin, `.\cmd\pigo`)
	buildCmd.Dir = srcDir
	buildCmd.Env = env
	var buildOut bytes.Buffer
	buildCmd.Stdout = &buildOut
	buildCmd.Stderr = &buildOut
	if err := buildCmd.Run(); err != nil {
		return fmt.Sprintf("go build pigo.new.exe failed:\n%s", buildOut.String()), err
	}

	// 3. Smoke check pigo.new.exe version
	smokeCmd := exec.CommandContext(tctx, newBin, "version")
	smokeOut, err := smokeCmd.CombinedOutput()
	if err != nil {
		_ = os.Remove(newBin)
		return fmt.Sprintf("smoke check failed: %v (%s)", err, string(smokeOut)), err
	}

	// Optional UI build
	if args.RebuildUI {
		newUI := filepath.Join(srcDir, "pigo-ui.new.exe")
		uiCmd := exec.CommandContext(tctx, goExe, "build", "-ldflags=-H windowsgui -s -w", "-o", newUI, `.\cmd\pigo-ui`)
		uiCmd.Dir = srcDir
		uiCmd.Env = env
		var uiOut bytes.Buffer
		uiCmd.Stdout = &uiOut
		uiCmd.Stderr = &uiOut
		if err := uiCmd.Run(); err != nil {
			return fmt.Sprintf("go build pigo-ui.new.exe failed:\n%s", uiOut.String()), err
		}
	}

	// 4. Write detached swap & health-probe script with automatic rollback
	addr := t.WebUIAddr
	if addr == "" {
		addr = "127.0.0.1:18790"
	}
	homeDir := t.HomeDir
	if homeDir == "" {
		homeDir = filepath.Join(os.Getenv("USERPROFILE"), ".pigo")
	}
	logFile := filepath.Join(homeDir, "gateway.log")
	swapScript := filepath.Join(homeDir, "swap_restart.ps1")

	tgt := ReplyTargetFromContext(ctx)
	noticePath := filepath.Join(homeDir, "pending_restart_notice.json")
	noticeBytes, _ := json.MarshalIndent(map[string]any{
		"channel": tgt.Channel,
		"chat_id": tgt.ChatID,
		"reason":  strings.TrimSpace(args.Reason),
		"ts":      time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	_ = os.WriteFile(noticePath, noticeBytes, 0o644)

	psContent := buildSwapRestartScript(srcDir, logFile, addr, args.Reason)
	if err := os.WriteFile(swapScript, []byte(psContent), 0o644); err != nil {
		return "", err
	}

	launcher := exec.Command("powershell.exe", "-NoProfile", "-WindowStyle", "Hidden", "-ExecutionPolicy", "Bypass", "-File", swapScript)
	if err := launcher.Start(); err != nil {
		return "", fmt.Errorf("failed to start swap script: %w", err)
	}

	return fmt.Sprintf("go test 通过，%s 编译校验成功（%s）。将在 2 秒后平滑热重启网关，若健康探活失败将自动回滚到旧版。", filepath.Base(newBin), strings.TrimSpace(string(smokeOut))), nil
}

func buildSwapRestartScript(srcDir, logFile, addr, reason string) string {
	// Prepend UTF-8 BOM so Windows PowerShell 5.1 parses non-ASCII paths (e.g. non-ASCII Windows workspace paths) accurately.
	return "\xef\xbb\xbf" + fmt.Sprintf(`$ErrorActionPreference = 'Continue'
Start-Sleep -Seconds 2
$srcDir = '%s'
$bin = Join-Path $srcDir 'pigo.exe'
$newBin = Join-Path $srcDir 'pigo.new.exe'
$bakBin = Join-Path $srcDir 'pigo.exe.bak'
$logFile = '%s'

if (-not (Test-Path $newBin)) {
    Add-Content -Path $logFile -Value "$(Get-Date -Format 'HH:mm:ss') [self_rebuild] ABORTED: new binary missing at $newBin" -Encoding UTF8
    exit 1
}

function Start-PiGoSilent {
    try {
        Start-ScheduledTask -TaskName 'PiGoGateway' -ErrorAction Stop
        return
    } catch {}
    Start-Process -FilePath $bin -ArgumentList @('gateway', '--log', $logFile) -WindowStyle Hidden | Out-Null
}

Get-Process pigo -ErrorAction SilentlyContinue | Stop-Process -Force
Start-Sleep -Milliseconds 700

if (Test-Path $bin) { Copy-Item $bin $bakBin -Force }
Move-Item $newBin $bin -Force

$uiNew = Join-Path $srcDir 'pigo-ui.new.exe'
if (Test-Path $uiNew) {
    Get-Process pigo-ui -ErrorAction SilentlyContinue | Stop-Process -Force
    Start-Sleep -Milliseconds 400
    Move-Item $uiNew (Join-Path $srcDir 'pigo-ui.exe') -Force
}

Start-PiGoSilent

$healthy = $false
for ($i = 0; $i -lt 30; $i++) {
    Start-Sleep -Milliseconds 500
    try {
        $r = Invoke-WebRequest -Uri 'http://%s/api/state' -TimeoutSec 2 -UseBasicParsing
        if ($r.StatusCode -eq 200) { $healthy = $true; break }
    } catch {}
}

if (-not $healthy) {
    Add-Content -Path $logFile -Value "$(Get-Date -Format 'HH:mm:ss') [self_rebuild] ROLLBACK_TRIGGERED: new binary failed health probe" -Encoding UTF8
    Get-Process pigo -ErrorAction SilentlyContinue | Stop-Process -Force
    Start-Sleep -Milliseconds 500
    if (Test-Path $bakBin) {
        Copy-Item $bakBin $bin -Force
        Start-PiGoSilent
    }
} else {
    Add-Content -Path $logFile -Value "$(Get-Date -Format 'HH:mm:ss') [self_rebuild] hot-swap succeeded (%s)" -Encoding UTF8
}
`, srcDir, logFile, addr, strings.ReplaceAll(reason, "'", ""))
}
