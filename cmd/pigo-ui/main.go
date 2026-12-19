//go:build windows

package main

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
)

const consoleURL = "http://127.0.0.1:18790"

var (
	modDwmapi                      = windows.NewLazySystemDLL("dwmapi.dll")
	procDwmExtendFrameIntoClient   = modDwmapi.NewProc("DwmExtendFrameIntoClientArea")
	procDwmSetWindowAttribute      = modDwmapi.NewProc("DwmSetWindowAttribute")
)

type margins struct {
	cxLeftWidth    int32
	cxRightWidth   int32
	cyTopHeight    int32
	cyBottomHeight int32
}

func applyWin11Acrylic(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	// Extend glass frame into entire client area
	m := margins{-1, -1, -1, -1}
	_, _, _ = procDwmExtendFrameIntoClient.Call(hwnd, uintptr(unsafe.Pointer(&m)))

	// DWMWA_USE_IMMERSIVE_DARK_MODE = 20
	darkMode := int32(1)
	_, _, _ = procDwmSetWindowAttribute.Call(hwnd, 20, uintptr(unsafe.Pointer(&darkMode)), unsafe.Sizeof(darkMode))

	// DWMWA_WINDOW_CORNER_PREFERENCE = 33, DWMWCP_ROUND = 2
	corner := int32(2)
	_, _, _ = procDwmSetWindowAttribute.Call(hwnd, 33, uintptr(unsafe.Pointer(&corner)), unsafe.Sizeof(corner))

	// DWMWA_SYSTEMBACKDROP_TYPE = 38, DWMSBT_TRANSIENTWINDOW (Acrylic) = 3
	backdrop := int32(3)
	_, _, _ = procDwmSetWindowAttribute.Call(hwnd, 38, uintptr(unsafe.Pointer(&backdrop)), unsafe.Sizeof(backdrop))
}

func ensureGatewayRunning() {
	cli := &http.Client{Timeout: 500 * time.Millisecond}
	if resp, err := cli.Get(consoleURL + "/api/state"); err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return
		}
	}

	exe, err := os.Executable()
	if err != nil {
		return
	}
	gwExe := filepath.Join(filepath.Dir(exe), "pigo.exe")
	if _, err := os.Stat(gwExe); err != nil {
		return
	}
	home, _ := os.UserHomeDir()
	logPath := filepath.Join(home, ".pigo", "gateway.log")

	cmd := exec.Command(gwExe, "gateway", "--log", logPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NO_WINDOW | windows.DETACHED_PROCESS,
	}
	_ = cmd.Start()

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := cli.Get(consoleURL + "/api/state"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func main() {
	// Force transparent WebView2 background so Win11 Acrylic shows through
	_ = os.Setenv("WEBVIEW2_DEFAULT_BACKGROUND_COLOR", "0")
	if k, err := windows.UTF16PtrFromString("WEBVIEW2_DEFAULT_BACKGROUND_COLOR"); err == nil {
		if v, err := windows.UTF16PtrFromString("0"); err == nil {
			_ = windows.SetEnvironmentVariable(k, v)
		}
	}

	ensureGatewayRunning()

	home, _ := os.UserHomeDir()
	dataPath := filepath.Join(home, ".pigo", "webview2")
	_ = os.MkdirAll(dataPath, 0o755)

	w := webview2.NewWithOptions(webview2.WebViewOptions{
		AutoFocus: true,
		DataPath:  dataPath,
		WindowOptions: webview2.WindowOptions{
			Title:  "PiGo 控制台",
			Width:  540,
			Height: 760,
			Center: true,
		},
	})
	if w == nil {
		fmt.Fprintln(os.Stderr, "failed to initialize WebView2")
		os.Exit(1)
	}
	defer w.Destroy()

	w.SetSize(540, 760, webview2.HintNone)
	applyWin11Acrylic(uintptr(w.Window()))
	w.Navigate(consoleURL + "/")
	w.Run()
}
