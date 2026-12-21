package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/millerled/pigo/internal/browser"
)

// ResolveBrowserProxy maps a browser proxy mode ("direct", "auto", "proxy", or explicit URL)
// into a concrete proxy URL for Chromium's --proxy-server flag.
func ResolveBrowserProxy(mode string) string {
	m := strings.TrimSpace(mode)
	switch strings.ToLower(m) {
	case "", "direct", "none":
		return ""
	case "auto", "proxy":
		return DetectLocalProxy()
	default:
		return m
	}
}

// BrowserTool exposes PiGo's native pure-Go CDP browser engine and optional
// Ego Lite (ego-browser) bridge as a single compact, lazy-loaded tool.
type BrowserTool struct {
	mgr *browser.Manager
}

func NewBrowserTool(mgr *browser.Manager) *BrowserTool {
	return &BrowserTool{mgr: mgr}
}

func (t *BrowserTool) Name() string { return "browser" }

func (t *BrowserTool) Description() string {
	return "On-demand native browser (pure-Go CDP with persistent profile, zero idle RAM, semantic @ref snapshots incl. Shadow DOM & same-origin iframes, batch execution, screenshot, visible hand_off for login/QR/CAPTCHA, plus optional Ego Lite ego-browser bridge). Prefer web_fetch for static pages; use browser for JS-rendered, interactive, or logged-in pages."
}

func (t *BrowserTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type": "string",
				"enum": []string{
					"status", "open", "snapshot", "click", "fill", "press", "select",
					"scroll", "wait", "eval", "screenshot", "tabs", "switch_tab",
					"close_tab", "batch", "hand_off", "close", "ego_run", "ego_skill",
				},
				"description": "Browser action to perform",
			},
			"url":            map[string]any{"type": "string", "description": "Target URL for open/hand_off"},
			"page":           map[string]any{"type": "string", "description": "Tab label (e.g. p1, p2); defaults to active tab"},
			"target":         map[string]any{"type": "string", "description": "Element ref from snapshot (e.g. @1) or CSS selector"},
			"value":          map[string]any{"type": "string", "description": "Input text for fill or option value/label for select"},
			"key":            map[string]any{"type": "string", "description": "Key name for press (e.g. Enter, Tab, Escape, ArrowDown)"},
			"direction":      map[string]any{"type": "string", "description": "Scroll direction: down (default), up, top, bottom"},
			"pixels":         map[string]any{"type": "integer", "description": "Scroll pixels (default 700)"},
			"ms":             map[string]any{"type": "integer", "description": "Wait duration or element timeout in ms"},
			"script":         map[string]any{"type": "string", "description": "JavaScript code for eval or ego_run"},
			"headed":         map[string]any{"type": "boolean", "description": "Run browser visibly instead of headless"},
			"new_tab":        map[string]any{"type": "boolean", "description": "Open URL in a new tab"},
			"full_page":      map[string]any{"type": "boolean", "description": "Capture full scrollable page screenshot"},
			"snapshot_after": map[string]any{"type": "boolean", "description": "Append fresh @ref snapshot after batch steps"},
			"proxy":          map[string]any{"type": "string", "description": "Optional proxy mode for browser launch: direct (default), auto, proxy, or explicit URL"},
			"max_chars":      map[string]any{"type": "integer", "description": "Max visible text chars in snapshot (default 4000)"},
			"steps": map[string]any{
				"type":        "array",
				"description": "Ordered steps for action=batch (open/click/fill/select/press/scroll/wait/eval/screenshot)",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"action":    map[string]any{"type": "string"},
						"url":       map[string]any{"type": "string"},
						"page":      map[string]any{"type": "string"},
						"target":    map[string]any{"type": "string"},
						"value":     map[string]any{"type": "string"},
						"key":       map[string]any{"type": "string"},
						"direction": map[string]any{"type": "string"},
						"pixels":    map[string]any{"type": "integer"},
						"ms":        map[string]any{"type": "integer"},
						"script":    map[string]any{"type": "string"},
						"full_page": map[string]any{"type": "boolean"},
					},
					"required": []string{"action"},
				},
			},
		},
		"required": []string{"action"},
	}
}

func (t *BrowserTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	if t.mgr == nil {
		return "", fmt.Errorf("browser manager is disabled")
	}
	var args struct {
		Action        string              `json:"action"`
		URL           string              `json:"url"`
		Page          string              `json:"page"`
		Target        string              `json:"target"`
		Value         string              `json:"value"`
		Key           string              `json:"key"`
		Direction     string              `json:"direction"`
		Pixels        int                 `json:"pixels"`
		MS            int                 `json:"ms"`
		Script        string              `json:"script"`
		Headed        bool                `json:"headed"`
		NewTab        bool                `json:"new_tab"`
		FullPage      bool                `json:"full_page"`
		SnapshotAfter bool                `json:"snapshot_after"`
		Proxy         string              `json:"proxy"`
		MaxChars      int                 `json:"max_chars"`
		Steps         []browser.BatchStep `json:"steps"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}

	act := strings.ToLower(strings.TrimSpace(args.Action))
	switch act {
	case "status":
		st := t.mgr.Status()
		b, _ := json.MarshalIndent(st, "", "  ")
		return string(b), nil

	case "open":
		snap, err := t.mgr.Open(ctx, args.URL, args.Page, args.Headed, args.Proxy, args.NewTab, args.MaxChars)
		if err != nil {
			return "", err
		}
		return snap.Format(), nil

	case "snapshot":
		snap, err := t.mgr.Snapshot(ctx, args.Page, args.MaxChars)
		if err != nil {
			return "", err
		}
		return snap.Format(), nil

	case "click":
		return t.mgr.Click(ctx, args.Page, args.Target)

	case "fill":
		return t.mgr.Fill(ctx, args.Page, args.Target, args.Value)

	case "select":
		return t.mgr.Select(ctx, args.Page, args.Target, args.Value)

	case "scroll":
		return t.mgr.Scroll(ctx, args.Page, args.Target, args.Direction, args.Pixels)

	case "press":
		return t.mgr.Press(ctx, args.Page, args.Key)

	case "wait":
		return t.mgr.Wait(ctx, args.Page, args.Target, args.MS)

	case "eval":
		return t.mgr.Eval(ctx, args.Page, args.Script)

	case "screenshot":
		p, err := t.mgr.Screenshot(ctx, args.Page, args.FullPage)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("截图已保存：%s\n如需查看截图内容请调用 inspect_image(path=%q)；如需发给用户请调用 send_media(path=%q)。", p, p, p), nil

	case "tabs":
		tabs, err := t.mgr.Tabs(ctx)
		if err != nil {
			return "", err
		}
		if len(tabs) == 0 {
			return "当前没有打开的浏览器标签页（浏览器处于休眠按需状态）。", nil
		}
		var sb strings.Builder
		for _, tab := range tabs {
			mark := " "
			if tab.Active {
				mark = "*"
			}
			sb.WriteString(fmt.Sprintf("%s [%s] %s — %s\n", mark, tab.Page, tab.Title, tab.URL))
		}
		return strings.TrimSpace(sb.String()), nil

	case "switch_tab":
		snap, err := t.mgr.SwitchTab(ctx, args.Page)
		if err != nil {
			return "", err
		}
		return snap.Format(), nil

	case "close_tab":
		if err := t.mgr.CloseTab(ctx, args.Page); err != nil {
			return "", err
		}
		return "已关闭标签页 " + args.Page, nil

	case "batch":
		return t.mgr.Batch(ctx, browser.BatchRequest{
			Page:          args.Page,
			Headed:        args.Headed,
			ProxyMode:     args.Proxy,
			Steps:         args.Steps,
			SnapshotAfter: args.SnapshotAfter,
			MaxChars:      args.MaxChars,
		})

	case "hand_off":
		return t.mgr.HandOff(ctx, args.URL, args.Page, args.Proxy)

	case "close":
		if err := t.mgr.Close(); err != nil {
			return "", err
		}
		return "已关闭原生浏览器并释放内存（持久化登录态已保留）。", nil

	case "ego_run":
		timeout := 60 * time.Second
		if args.MS > 0 {
			timeout = time.Duration(args.MS) * time.Millisecond
		}
		return browser.RunEgoScript(ctx, t.mgr.CacheDir(), args.Script, timeout)

	case "ego_skill":
		return browser.GetEgoSkillGuide(ctx)

	default:
		return "", fmt.Errorf("unknown browser action %q", args.Action)
	}
}
