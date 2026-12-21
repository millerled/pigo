package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/millerled/pigo/internal/llm"
	"github.com/millerled/pigo/internal/session"
)

// StartCompactionWatchdog runs a background 60s ticker that triggers post-midnight 1h idle compaction.
func (a *Agent) StartCompactionWatchdog(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				a.checkMidnightIdleCompaction(ctx, now)
			}
		}
	}()
}

func (a *Agent) checkMidnightIdleCompaction(ctx context.Context, now time.Time) {
	a.pruneStaleSkills()
	idleMin := a.cfg.Model.MidnightIdleMinutes
	if idleMin <= 0 {
		idleMin = 60
	}
	keys := a.store.AllChatKeys()
	if len(keys) == 0 {
		keys = []string{"main"}
	}
	for _, chatKey := range keys {
		if chatKey == "subagent" || strings.HasPrefix(chatKey, "cron_") || strings.HasPrefix(chatKey, "task_") {
			continue
		}
		if a.ActiveTurnCount(chatKey) > 0 || a.RunningTasksCount() > 0 {
			continue
		}
		if shouldRunMidnightCompact(a.store.GetMeta(chatKey), now, idleMin) {
			lk := a.store.ChatLock(chatKey)
			lk.Lock()
			// Re-check under lock
			if shouldRunMidnightCompact(a.store.GetMeta(chatKey), now, idleMin) {
				sessID := a.store.ActiveSessionID(chatKey)
				history, err := a.store.Load(sessID)
				if err == nil && len(history) >= 4 {
					log.Printf("[compact] triggering midnight 1h-idle compaction for %s (%d msgs)", chatKey, len(history))
					if _, err := a.runCompactionLocked(ctx, chatKey, sessID, history, "午夜静默自动整理", 4); err != nil {
						log.Printf("[compact] midnight compaction failed for %s: %v", chatKey, err)
					} else {
						a.store.MarkMidnightCompacted(chatKey, now.Format("2006-01-02"))
					}
				} else {
					a.store.MarkMidnightCompacted(chatKey, now.Format("2006-01-02"))
				}
			}
			lk.Unlock()
		}
	}
}

// shouldRunMidnightCompact returns true once per calendar day after 00:00 when the chat has been idle
// for at least idleMinutes since max(today 00:00, last_activity_at).
func shouldRunMidnightCompact(meta session.ChatMeta, now time.Time, idleMinutes int) bool {
	if meta.LastActivityAt.IsZero() {
		return false
	}
	today := now.Format("2006-01-02")
	if meta.LastMidnightCompactDate == today {
		return false
	}
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if now.Before(midnight) {
		return false
	}
	anchor := midnight
	if meta.LastActivityAt.After(midnight) {
		anchor = meta.LastActivityAt
	}
	return now.Sub(anchor) >= time.Duration(idleMinutes)*time.Minute
}

// runCompactionLocked executes Layer 3 (Memory Harvest) + Layer 2 (Structured Rolling Summary)
// and appends a permanent visual marker to timeline.jsonl. Caller must hold ChatLock(chatKey).
func (a *Agent) runCompactionLocked(
	ctx context.Context,
	chatKey, sessID string,
	history []session.Message,
	reason string,
	keepRecent int,
) ([]session.Message, error) {
	if len(history) <= keepRecent {
		return history, nil
	}

	// Tier 3: Memory Harvest into personal_memory MCP (best-effort, non-blocking on error)
	harvested := a.harvestMemories(ctx, chatKey, history)

	// Tier 2: Structured 5-section rolling summary
	summary, err := a.summarizeHistory(ctx, chatKey, history)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(summary) == "" {
		return nil, fmt.Errorf("compaction summary was empty; keeping original history")
	}

	compacted, err := a.store.Compact(sessID, summary, keepRecent)
	if err != nil {
		return nil, err
	}
	a.store.SetLastPromptTokens(chatKey, session.EstimateTokens(compacted))

	markerText := fmt.Sprintf("✦ 上下文已自动压缩（%s：%d → %d 条）· 永久时间线完整保留", reason, len(history), len(compacted))
	if harvested > 0 {
		markerText += fmt.Sprintf(" · 已沉淀 %d 条长期记忆", harvested)
	}
	marker := session.Message{
		Role:      "assistant",
		Channel:   "system",
		EventType: "compaction",
		Content:   markerText,
		Timestamp: time.Now(),
	}
	_ = a.store.AppendTimelineOnly(sessID, marker)
	a.broadcast(UIEvent{Type: "message", Message: marker})

	return compacted, nil
}

func (a *Agent) harvestMemories(ctx context.Context, chatKey string, history []session.Message) int {
	if a.mcpMgr == nil || !a.mcpMgr.HasConnected("personal_memory") {
		return 0
	}
	var sb strings.Builder
	for _, m := range history {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		txt := strings.TrimSpace(m.Content)
		if txt == "" || strings.HasPrefix(txt, "[Compacted") {
			continue
		}
		if len(txt) > 500 {
			txt = txt[:500] + "..."
		}
		sb.WriteString(fmt.Sprintf("%s: %s\n", m.Role, txt))
	}
	if sb.Len() < 80 {
		return 0
	}

	a.mu.RLock()
	pName, prov, modelName, err := a.cfg.ResolveProvider(a.store.ModelOverride(chatKey))
	a.mu.RUnlock()
	if err != nil {
		return 0
	}

	hctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	client := llm.NewClient(prov)
	resp, err := client.Chat(hctx, llm.ChatRequest{
		Model: modelName,
		Messages: []llm.WireMessage{
			{
				Role: "system",
				Content: `从以下对话中提炼 0 到 3 条值得跨天长期记住的高价值事实（用户偏好、明确决定、项目进展、踩坑修复或重要人物事件）。
严禁写入 API Key、Token、密码、验证码或寒暄废话。若无值得长期记住的内容，返回 []。
严格输出 JSON 数组，每项包含: {"kind":"decision|preference|status|event|lesson","project":"项目名或空","title":"简短标题","content":"完整来龙去脉"}`,
			},
			{Role: "user", Content: sb.String()},
		},
	})
	if err != nil {
		return 0
	}
	a.recordUsage("harvest", pName, modelName, resp.Usage, nil, resp.Content)

	raw := strings.TrimSpace(resp.Content)
	if start := strings.Index(raw, "["); start >= 0 {
		if end := strings.LastIndex(raw, "]"); end > start {
			raw = raw[start : end+1]
		}
	}
	var items []struct {
		Kind    string `json:"kind"`
		Project string `json:"project"`
		Title   string `json:"title"`
		Content string `json:"content"`
	}
	if json.Unmarshal([]byte(raw), &items) != nil || len(items) == 0 {
		return 0
	}

	saved := 0
	for i, it := range items {
		if i >= 3 || strings.TrimSpace(it.Content) == "" {
			break
		}
		kind := strings.TrimSpace(it.Kind)
		if kind == "" {
			kind = "status"
		}
		_, err := a.mcpMgr.CallTool(hctx, "personal_memory", "propose_memory", map[string]any{
			"kind":       kind,
			"project":    it.Project,
			"title":      it.Title,
			"content":    it.Content,
			"confidence": 0.85,
			"agent_id":   a.cfg.Memory.AgentID,
		})
		if err == nil {
			saved++
		}
	}
	return saved
}
