package browser

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// RunEgoScript executes a UTF-8 JavaScript snippet against an installed Ego Lite
// browser using a temporary .mjs file (avoiding Windows PowerShell quoting issues).
func RunEgoScript(ctx context.Context, cacheDir, script string, timeout time.Duration) (string, error) {
	ego := DiscoverEgoBrowser()
	if ego == "" {
		return "", fmt.Errorf("ego-browser CLI not found on PATH; install Ego Lite from https://lite.ego.app or use native browser actions (open/snapshot/click/fill/batch)")
	}
	script = strings.TrimSpace(script)
	if script == "" {
		return "", fmt.Errorf("script must not be empty")
	}
	if cacheDir == "" {
		cacheDir = os.TempDir()
	}
	_ = os.MkdirAll(cacheDir, 0o755)

	filePath := filepath.Join(cacheDir, fmt.Sprintf("ego_%d.mjs", time.Now().UnixNano()))
	if err := os.WriteFile(filePath, []byte(script), 0o600); err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(filePath) }()

	fileURL := "file:///" + strings.TrimPrefix(filepath.ToSlash(filePath), "/")
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(rctx, ego, "nodejs", "-e", fmt.Sprintf("await import('%s')", fileURL))
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	out := strings.TrimSpace(buf.String())
	if err != nil {
		if out != "" {
			return out, fmt.Errorf("ego-browser failed: %w", err)
		}
		return "", fmt.Errorf("ego-browser failed: %w", err)
	}
	return out, nil
}

// GetEgoSkillGuide returns the versioned usage guide printed by `ego-browser skill`.
func GetEgoSkillGuide(ctx context.Context) (string, error) {
	ego := DiscoverEgoBrowser()
	if ego == "" {
		return "", fmt.Errorf("ego-browser CLI not found on PATH; install Ego Lite from https://lite.ego.app")
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(rctx, ego, "skill")
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return strings.TrimSpace(buf.String()), err
	}
	return strings.TrimSpace(buf.String()), nil
}
