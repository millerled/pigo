package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/millerled/pigo/internal/llm"
	"github.com/millerled/pigo/internal/session"
	"github.com/millerled/pigo/internal/skills"
)

// InvalidateSkills forces immediate skill re-discovery on the next prompt build.
func (a *Agent) InvalidateSkills() {
	a.mu.Lock()
	a.skillsScanAt = time.Time{}
	a.mu.Unlock()
}

// AppendMediaTimeline adds an inline image/file notice to the continuous desktop timeline.
func (a *Agent) AppendMediaTimeline(channel, filePath, caption string) {
	chatKey := a.ChatKey(channel, "desktop")
	sessID := a.store.ActiveSessionID(chatKey)
	ext := strings.ToLower(filepath.Ext(filePath))
	var md string
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		md = fmt.Sprintf("![%s](/api/media?path=%s)", filepath.Base(filePath), url.QueryEscape(filePath))
	default:
		md = fmt.Sprintf("📎 已发送文件：`%s`", filePath)
	}
	if strings.TrimSpace(caption) != "" {
		md = strings.TrimSpace(caption) + "\n" + md
	}
	msg := session.Message{
		Role:      "assistant",
		Channel:   channel,
		Content:   md,
		Timestamp: time.Now(),
	}
	_ = a.store.AppendTimelineOnly(sessID, msg)
	a.broadcast(UIEvent{Type: "message", Message: msg})
}

func (a *Agent) maybeAutoDistillSkill(chatKey, userTask, toolLog, finalReply string) {
	if _, ok := a.registry.Get("skill_manage"); !ok {
		return
	}
	a.mu.RLock()
	pName, prov, modelName, err := a.cfg.ResolveProvider(a.store.ModelOverride(chatKey))
	a.mu.RUnlock()
	if err != nil {
		return
	}

	var existingNames []string
	for _, s := range a.currentSkills() {
		if s.UserOwned {
			existingNames = append(existingNames, s.Name+": "+s.Description)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	client := llm.NewClient(prov)
	prompt := fmt.Sprintf(`User task: %s

Tools executed:
%s

Final reply:
%s

Existing personal skills:
%s`, truncateStr(userTask, 400), truncateStr(toolLog, 1800), truncateStr(finalReply, 500), strings.Join(existingNames, "\n"))

	resp, err := client.Chat(ctx, llm.ChatRequest{
		Model: modelName,
		Messages: []llm.WireMessage{
			{
				Role: "system",
				Content: `判断刚才的多步操作是否包含值得复用的机器/工作流技能（例如固定命令流、环境排查套路、特定脚本操作、用户反复使用的流程）。
严格标准：
- 一次性闲聊、简单查询、或已完全覆盖的技能 -> 返回 {"action":"skip"}。
- 严禁包含任何 API Key、Token、密码或个人隐私。
- 若值得沉淀或补充现有技能，严格返回 JSON：
  {"action":"create|patch","name":"english-slug","description":"一句话适用场景","triggers":["触发词"],"content":"## 步骤\n1. ..."}`,
			},
			{Role: "user", Content: prompt},
		},
	})
	if err != nil {
		return
	}
	a.recordUsage("skill_distill", pName, modelName, resp.Usage, nil, resp.Content)

	raw := strings.TrimSpace(resp.Content)
	if start := strings.Index(raw, "{"); start >= 0 {
		if end := strings.LastIndex(raw, "}"); end > start {
			raw = raw[start : end+1]
		}
	}
	var res struct {
		Action      string   `json:"action"`
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Triggers    []string `json:"triggers"`
		Content     string   `json:"content"`
	}
	if json.Unmarshal([]byte(raw), &res) != nil {
		return
	}
	if res.Action != "create" && res.Action != "patch" {
		return
	}
	if strings.TrimSpace(res.Name) == "" || strings.TrimSpace(res.Content) == "" {
		return
	}

	argsBytes, _ := json.Marshal(map[string]any{
		"action":       res.Action,
		"name":         res.Name,
		"description":  res.Description,
		"triggers":     res.Triggers,
		"content":      res.Content,
		"auto_created": true,
	})
	out, execErr := a.registry.Execute(ctx, "skill_manage", string(argsBytes))
	if execErr == nil {
		log.Printf("[skills] auto-distilled (%s): %s", res.Action, out)
		a.InvalidateSkills()
	}
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func (a *Agent) pruneStaleSkills() {
	if len(a.cfg.Skills.Dirs) == 0 {
		return
	}
	if n := skills.PruneStale(a.cfg.Skills.Dirs[0], 30); n > 0 {
		log.Printf("[skills] archived %d unused auto-created skill(s)", n)
		a.InvalidateSkills()
	}
}

// SkillSearchTool searches the full skill library (including shared SkillLibrary) on demand.
type SkillSearchTool struct {
	ag *Agent
}

func (t *SkillSearchTool) Name() string { return "skill_search" }
func (t *SkillSearchTool) Description() string {
	return "Search the local and shared SkillLibrary skills by keyword and return matching SKILL.md paths to read on demand."
}
func (t *SkillSearchTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{"type": "string", "description": "Keyword(s) describing the task or domain"},
			"limit": map[string]any{"type": "integer", "description": "Max results (default 6)"},
		},
		"required": []string{"query"},
	}
}
func (t *SkillSearchTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	matches := skills.Search(t.ag.currentSkills(), args.Query, args.Limit)
	if len(matches) == 0 {
		return fmt.Sprintf("未找到匹配 %q 的技能。", args.Query), nil
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("找到 %d 个匹配技能（可用 read_file 读取对应 SKILL.md）：\n", len(matches)))
	for _, s := range matches {
		tag := "[共享]"
		if s.UserOwned {
			tag = "[个人]"
		}
		sb.WriteString(fmt.Sprintf("- %s %s (`%s`): %s\n", tag, s.Name, s.Path, s.Description))
	}
	return strings.TrimSpace(sb.String()), nil
}
