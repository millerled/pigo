package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/millerled/pigo/internal/tools"
)

// SelfImproveCodeTool delegates Go source self-improvements to the strongest
// available coding model in an isolated background task with git + tests + self_rebuild.
type SelfImproveCodeTool struct {
	ag *Agent
}

func (t *SelfImproveCodeTool) sourceDir() string {
	t.ag.mu.RLock()
	srcDir := strings.TrimSpace(t.ag.cfg.SourceDir)
	t.ag.mu.RUnlock()
	if srcDir == "" {
		return "."
	}
	return srcDir
}

func (t *SelfImproveCodeTool) Name() string { return "self_improve_code" }
func (t *SelfImproveCodeTool) Description() string {
	return "Delegate a PiGo Go source-code improvement in the configured source directory to the strongest available coding model in an isolated background task (git status -> surgical edit -> go test -> git diff -> self_rebuild)."
}
func (t *SelfImproveCodeTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"goal":            map[string]any{"type": "string", "description": "Clear engineering requirement to implement in the PiGo source directory"},
			"context_summary": map[string]any{"type": "string", "description": "Optional relevant error logs, file paths, or user feedback"},
			"model":           map[string]any{"type": "string", "description": "Optional coding model override (defaults to strongest configured coding model)"},
		},
		"required": []string{"goal"},
	}
}

func (t *SelfImproveCodeTool) pickCodingModel(explicit string) string {
	explicit = strings.TrimSpace(explicit)
	if explicit != "" {
		return explicit
	}
	preferred := []string{
		"magpie/opendesign/claude-sonnet-5.5",
		"magpie/xingchi/gpt-6.1-sol",
		"magpie/opendesign/claude-sonnet-5",
	}
	avail := make(map[string]bool)
	t.ag.mu.RLock()
	for pName, p := range t.ag.cfg.Providers {
		for _, m := range p.Models {
			avail[pName+"/"+m] = true
		}
	}
	def := t.ag.cfg.Model.Provider + "/" + t.ag.cfg.Model.Default
	t.ag.mu.RUnlock()

	for _, cand := range preferred {
		if avail[cand] {
			return cand
		}
	}
	return def
}

func (t *SelfImproveCodeTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Goal           string `json:"goal"`
		ContextSummary string `json:"context_summary"`
		Model          string `json:"model"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	goal := strings.TrimSpace(args.Goal)
	if goal == "" {
		return "", fmt.Errorf("goal must not be empty")
	}

	codingModel := t.pickCodingModel(args.Model)
	tgt := tools.ReplyTargetFromContext(ctx)
	ch := strings.TrimSpace(tgt.Channel)
	if ch == "" {
		ch = "webui"
	}
	chatID := strings.TrimSpace(tgt.ChatID)
	if chatID == "" && ch == "webui" {
		chatID = "desktop"
	}

	fullGoal := goal
	if ctxSum := strings.TrimSpace(args.ContextSummary); ctxSum != "" {
		fullGoal += "\n\n[上下文与反馈]\n" + ctxSum
	}
	sysExtra := fmt.Sprintf(`你是 PiGo 源码自改进工程师（工作目录 %s）。严格按以下流程执行：`, t.sourceDir()) + `
1. 先用 run_command 检查 git status，并读取相关源码文件确认上下文（严禁盲改）。
2. 使用 update_plan 拆解 3~5 步，做最小外科手术式修改，并补充或更新对应单元测试。
3. 执行 go test ./... 确认全量通过，并查看 git diff --stat 核对改动范围（如需更高强度审查，可通过 mcp_call_tool 调用 acp-hub 的 codex）。
4. 全部通过后，调用 self_rebuild(reason=...) 完成热替换重启（严禁直接用 run_command 强杀 pigo.exe）。`

	info, err := t.ag.taskMgr.Start(t.ag, StartTaskRequest{
		Title:         "源码自改进 · " + truncateRunes(goal, 18),
		Goal:          fullGoal,
		MaxTurns:      28,
		Model:         codingModel,
		OriginChannel: ch,
		OriginChatID:  chatID,
		OriginChatKey: t.ag.ChatKey(ch, chatID),
		ExcludeTools:  []string{"task_start", "self_improve_code"},
		SystemExtra:   sysExtra,
	})
	if err != nil {
		return "", err
	}
	log.Printf("[self_improve_code] started task #%s using model=%s", info.ID, codingModel)
	return fmt.Sprintf("已将源码自改进任务 #%s 委派给强编码模型 `%s` 在后台执行（完成后会自动跑测试、热重启并推送回执）。", info.ID, codingModel), nil
}
