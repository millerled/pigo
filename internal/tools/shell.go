package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// decodeConsoleOutput converts raw child-process output into valid UTF-8.
// On Windows many child runtimes (Python, some CLIs) write to a pipe using the
// active ANSI code page (GBK/936) regardless of the parent's console settings,
// which would otherwise surface as mojibake in tool results.
func decodeConsoleOutput(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if utf8.Valid(b) {
		return string(b)
	}
	if dec := simplifiedchinese.GB18030.NewDecoder(); dec != nil {
		if out, err := dec.Bytes(b); err == nil && utf8.Valid(out) {
			return string(out)
		}
	}
	return strings.ToValidUTF8(string(b), "\uFFFD")
}

type RunCommandTool struct {
	Cwd        string
	TimeoutSec int
}

func (t *RunCommandTool) Name() string { return "run_command" }
func (t *RunCommandTool) Description() string {
	return "Execute a shell command (PowerShell on Windows) and return stdout/stderr and exit code."
}
func (t *RunCommandTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":     map[string]any{"type": "string", "description": "Command to execute"},
			"cwd":         map[string]any{"type": "string", "description": "Optional working directory"},
			"timeout_sec": map[string]any{"type": "integer", "description": "Optional timeout in seconds"},
			"use_proxy":   map[string]any{"type": "boolean", "description": "If true, inject local HTTP/HTTPS proxy env vars (e.g. Clash 127.0.0.1:7897) into the command"},
		},
		"required": []string{"command"},
	}
}

func (t *RunCommandTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Command    string `json:"command"`
		Cwd        string `json:"cwd"`
		TimeoutSec int    `json:"timeout_sec"`
		UseProxy   bool   `json:"use_proxy"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if strings.TrimSpace(args.Command) == "" {
		return "", fmt.Errorf("command must not be empty")
	}

	timeout := t.TimeoutSec
	if args.TimeoutSec > 0 {
		timeout = args.TimeoutSec
	}
	if timeout <= 0 {
		timeout = 120
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		wrapped := "$OutputEncoding = [System.Text.UTF8Encoding]::new($false); [Console]::OutputEncoding = $OutputEncoding; " + args.Command
		cmd = exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", wrapped)
	} else {
		cmd = exec.Command("sh", "-c", args.Command)
	}
	cmd.Dir = absPath(t.Cwd, args.Cwd)
	env := os.Environ()
	proxyNote := ""
	if runtime.GOOS == "windows" {
		// Force common interpreter runtimes to emit UTF-8 into the pipe so the
		// console code page can't corrupt non-ASCII output.
		env = append(env,
			"PYTHONIOENCODING=utf-8",
			"PYTHONUTF8=1",
			"PYTHONLEGACYWINDOWSSTDIO=0",
		)
	}
	if args.UseProxy {
		if px := DetectLocalProxy(); px != "" {
			env = append(env, "HTTP_PROXY="+px, "HTTPS_PROXY="+px, "ALL_PROXY="+px)
			proxyNote = fmt.Sprintf("[proxy injected: %s]\n", px)
		} else {
			proxyNote = "[proxy requested, but no local proxy detected]\n"
		}
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return "", err
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	var waitErr error
	timedOut := false
	select {
	case waitErr = <-done:
	case <-runCtx.Done():
		timedOut = true
		if cmd.Process != nil {
			if runtime.GOOS == "windows" {
				_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
			} else {
				_ = cmd.Process.Kill()
			}
		}
		waitErr = <-done
	}

	var sb strings.Builder
	if proxyNote != "" {
		sb.WriteString(proxyNote)
	}
	exitCode := 0
	if waitErr != nil {
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	if timedOut {
		sb.WriteString(fmt.Sprintf("Command timed out after %ds\n", timeout))
	} else {
		sb.WriteString(fmt.Sprintf("Exit code: %d\n", exitCode))
	}
	if outStr := strings.TrimSpace(decodeConsoleOutput(stdout.Bytes())); outStr != "" {
		sb.WriteString("STDOUT:\n" + outStr + "\n")
	}
	if errStr := strings.TrimSpace(decodeConsoleOutput(stderr.Bytes())); errStr != "" {
		sb.WriteString("STDERR:\n" + errStr + "\n")
	}
	if timedOut {
		return sb.String(), fmt.Errorf("command timed out after %ds", timeout)
	}
	return sb.String(), nil
}
