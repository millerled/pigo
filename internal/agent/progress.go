package agent

import (
	"encoding/json"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/millerled/pigo/internal/session"
)

// ProgressEvent represents a user-facing phase update: a plan checklist,
// human phase commentary, or a compact tool status line (never raw chain-of-thought).
type ProgressEvent struct {
	Turn       int                `json:"turn"`
	Kind       string             `json:"kind"` // "plan" | "commentary" | "tool"
	Commentary string             `json:"commentary,omitempty"`
	ToolLine   string             `json:"tool_line,omitempty"`
	Plan       *session.PlanState `json:"plan,omitempty"`
	Formatted  string             `json:"formatted"`
}

var toolProgressLabels = map[string]string{
	"run_command":    "执行命令",
	"read_file":      "读取文件",
	"write_file":     "写入文件",
	"edit_file":      "修改文件",
	"list_dir":       "查看目录",
	"grep_files":     "搜索文件",
	"web_search":     "联网搜索",
	"web_fetch":      "抓取网页",
	"generate_image": "生成图片",
	"inspect_image":  "识图分析",
	"send_media":     "发送文件",
	"cron_add":       "设置定时任务",
	"cron_list":      "查看定时任务",
	"cron_remove":    "取消定时任务",
	"spawn_subagent": "运行子任务",
	"mcp_list_tools": "查看外部工具",
	"mcp_call_tool":  "调用外部工具",
	"skill_manage":   "更新技能",
	"self_rebuild":   "自我升级",
	"task_start":     "派发后台任务",
	"task_list":      "查看后台任务",
	"task_status":    "查询任务进度",
	"task_cancel":    "取消后台任务",
	"task_steer":     "向后台任务发纠偏",
	"self_improve_code": "委派强编码模型改进源码",
	"skill_search":      "检索技能库",
	"network_proxy":     "检测/使用代理",
	"browser":           "操控浏览器",
	"update_plan":       "更新任务计划",
}

var (
	progressBearerRe = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-]{12,}`)
	progressSKRe     = regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{12,}\b`)
	progressCodeRe   = regexp.MustCompile("(?s)```[\\s\\S]*?```")
	progressSpaceRe  = regexp.MustCompile(`\s+`)
)

func redactProgressText(s string) string {
	s = progressBearerRe.ReplaceAllString(s, `${1}<redacted>`)
	s = progressSKRe.ReplaceAllString(s, `<redacted:sk-...>`)
	return s
}

func condenseThought(raw string, maxRunes int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = progressCodeRe.ReplaceAllString(s, " ")
	s = redactProgressText(s)
	s = progressSpaceRe.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if maxRunes > 0 {
		s = truncateRunes(s, maxRunes)
	}
	return s
}

func safeToolTargetHint(name, rawArgs string) string {
	if name == "run_command" {
		return ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(rawArgs)), &m) != nil || len(m) == 0 {
		return ""
	}
	str := func(k string) string {
		v, _ := m[k].(string)
		return strings.TrimSpace(v)
	}
	switch name {
	case "read_file", "write_file", "edit_file", "list_dir", "inspect_image":
		p := str("path")
		if p == "" {
			return ""
		}
		base := filepath.Base(strings.ReplaceAll(p, "\\", "/"))
		if base == "" || base == "." || base == "/" {
			return ""
		}
		return truncateRunes(redactProgressText(base), 24)
	case "grep_files":
		pat := str("pattern")
		if pat == "" {
			return ""
		}
		return truncateRunes(redactProgressText(pat), 16)
	case "web_search":
		q := str("query")
		if q == "" {
			return ""
		}
		return truncateRunes(redactProgressText(q), 18)
	case "web_fetch":
		u := str("url")
		if u == "" {
			return ""
		}
		if parsed, err := url.Parse(u); err == nil && parsed.Host != "" {
			return truncateRunes(parsed.Host, 24)
		}
		return ""
	case "task_start":
		title := str("title")
		if title == "" {
			return ""
		}
		return truncateRunes(redactProgressText(title), 18)
	case "skill_manage":
		n := str("name")
		if n == "" {
			return ""
		}
		return truncateRunes(redactProgressText(n), 20)
	case "browser":
		act := str("action")
		u := str("url")
		if u != "" {
			if parsed, err := url.Parse(u); err == nil && parsed.Host != "" {
				if act != "" {
					return truncateRunes(act+":"+parsed.Host, 28)
				}
				return truncateRunes(parsed.Host, 24)
			}
		}
		if act != "" {
			return truncateRunes(act, 18)
		}
		return ""
	case "mcp_call_tool":
		srv := str("server")
		tl := str("tool")
		if srv != "" && tl != "" {
			return truncateRunes(srv+"/"+tl, 26)
		}
		if tl != "" {
			return truncateRunes(tl, 24)
		}
		return ""
	default:
		return ""
	}
}

// formatToolProgress turns a batch of tool calls into a short human-readable
// status line, e.g. "🔧 正在读取文件(agent.go)、执行命令…".
func formatToolProgress(calls []session.ToolCall) string {
	labels := make([]string, 0, len(calls))
	seen := make(map[string]bool, len(calls))
	for _, c := range calls {
		name := strings.TrimSpace(c.Function.Name)
		if name == "" {
			continue
		}
		label, ok := toolProgressLabels[name]
		if !ok {
			label = name
		}
		if hint := safeToolTargetHint(name, c.Function.Arguments); hint != "" {
			label = label + "(" + hint + ")"
		}
		if seen[label] {
			continue
		}
		seen[label] = true
		labels = append(labels, label)
	}
	if len(labels) == 0 {
		return ""
	}
	return "🔧 正在" + strings.Join(labels, "、") + "…"
}

// buildTurnProgressEvents extracts user-facing phase commentary and non-plan tool
// status lines from a tool-calling turn. Raw LLM reasoning_content is never exposed.
func buildTurnProgressEvents(turn int, interimContent string, calls []session.ToolCall) []ProgressEvent {
	if len(calls) == 0 {
		return nil
	}
	hasPlanCall := false
	var nonPlan []session.ToolCall
	for _, c := range calls {
		if strings.TrimSpace(c.Function.Name) == "update_plan" {
			hasPlanCall = true
		} else {
			nonPlan = append(nonPlan, c)
		}
	}
	var events []ProgressEvent
	if !hasPlanCall {
		if commentary := condenseThought(interimContent, 200); commentary != "" {
			events = append(events, ProgressEvent{
				Turn:       turn,
				Kind:       "commentary",
				Commentary: commentary,
				Formatted:  "👉 " + commentary,
			})
		}
	}
	if len(nonPlan) > 0 {
		if toolLine := formatToolProgress(nonPlan); toolLine != "" {
			events = append(events, ProgressEvent{
				Turn:      turn,
				Kind:      "tool",
				ToolLine:  toolLine,
				Formatted: toolLine,
			})
		}
	}
	return events
}
