package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/millerled/pigo/internal/session"
	"github.com/millerled/pigo/internal/tools"
)

// DeliveryRouter pushes proactive background task results back to the originating IM channel.
type DeliveryRouter interface {
	SendText(ctx context.Context, channel, chatID, text string) error
}

// TaskInfo is the JSON-serializable state of a background task.
type TaskInfo struct {
	ID            string     `json:"id"`
	Title         string     `json:"title"`
	Goal          string     `json:"goal"`
	Status        string     `json:"status"` // running | done | failed | cancelled | interrupted
	Progress      string     `json:"progress,omitempty"`
	Milestones    []string   `json:"milestones,omitempty"`
	OriginChannel string     `json:"origin_channel,omitempty"`
	OriginChatID  string     `json:"origin_chat_id,omitempty"`
	OriginChatKey string     `json:"origin_chat_key,omitempty"`
	Model         string     `json:"model,omitempty"`
	Result        string             `json:"result,omitempty"`
	Error         string             `json:"error,omitempty"`
	Plan          *session.PlanState `json:"plan,omitempty"`
	StartedAt     time.Time          `json:"started_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`
	ElapsedSec    int64      `json:"elapsed_sec"`
}

type managedTask struct {
	info       TaskInfo
	cancel     context.CancelFunc
	steerMu    sync.Mutex
	steerInbox []string
}

func (mt *managedTask) pushSteer(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	mt.steerMu.Lock()
	mt.steerInbox = append(mt.steerInbox, msg)
	mt.steerMu.Unlock()
}

func (mt *managedTask) drainSteer() []steerItem {
	mt.steerMu.Lock()
	defer mt.steerMu.Unlock()
	if len(mt.steerInbox) == 0 {
		return nil
	}
	out := make([]steerItem, len(mt.steerInbox))
	for i, s := range mt.steerInbox {
		out[i] = steerItem{Text: s}
	}
	mt.steerInbox = nil
	return out
}

type StartTaskRequest struct {
	Title         string
	Goal          string
	MaxTurns      int
	Model         string
	OriginChannel string
	OriginChatID  string
	OriginChatKey string
	ExcludeTools  []string
	SystemExtra   string
}

// TaskManager runs isolated background tasks concurrently with foreground conversations.
type TaskManager struct {
	mu            sync.Mutex
	storePath     string
	tasks         map[string]*managedTask
	order         []string
	nextSeq       int
	maxConcurrent int
	taskTimeout   time.Duration
}

func NewTaskManager(homeDir string) *TaskManager {
	m := &TaskManager{
		storePath:     filepath.Join(homeDir, "tasks.json"),
		tasks:         make(map[string]*managedTask),
		maxConcurrent: 6,
		taskTimeout:   30 * time.Minute,
	}
	m.load()
	return m
}

func (m *TaskManager) load() {
	raw, err := os.ReadFile(m.storePath)
	if err != nil {
		return
	}
	var list []TaskInfo
	if json.Unmarshal(raw, &list) != nil {
		return
	}
	dirty := false
	for _, info := range list {
		if info.ID == "" {
			continue
		}
		if strings.HasPrefix(info.ID, "t-") {
			if n, err := strconv.Atoi(strings.TrimPrefix(info.ID, "t-")); err == nil && n > m.nextSeq {
				m.nextSeq = n
			}
		}
		if info.Status == "running" {
			info.Status = "interrupted"
			now := time.Now()
			info.FinishedAt = &now
			info.UpdatedAt = now
			dirty = true
		}
		m.tasks[info.ID] = &managedTask{info: info}
		m.order = append(m.order, info.ID)
	}
	if dirty {
		m.saveLocked()
	}
}

func (m *TaskManager) saveLocked() {
	if len(m.order) > 40 {
		drop := len(m.order) - 40
		for _, id := range m.order[:drop] {
			if t, ok := m.tasks[id]; ok && t.info.Status != "running" {
				delete(m.tasks, id)
			}
		}
		kept := make([]string, 0, 40)
		for _, id := range m.order {
			if _, ok := m.tasks[id]; ok {
				kept = append(kept, id)
			}
		}
		m.order = kept
	}
	out := make([]TaskInfo, 0, len(m.order))
	for _, id := range m.order {
		if t, ok := m.tasks[id]; ok {
			out = append(out, cloneTaskInfo(t.info))
		}
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return
	}
	tmp := m.storePath + ".tmp"
	if os.WriteFile(tmp, data, 0o644) == nil {
		_ = os.Rename(tmp, m.storePath)
	}
}

func cloneTaskInfo(in TaskInfo) TaskInfo {
	out := in
	if len(in.Milestones) > 0 {
		out.Milestones = append([]string(nil), in.Milestones...)
	}
	if in.Plan != nil {
		out.Plan = ClonePlan(in.Plan)
	}
	if out.Status == "running" {
		out.ElapsedSec = int64(time.Since(out.StartedAt).Seconds())
	} else if out.FinishedAt != nil {
		out.ElapsedSec = int64(out.FinishedAt.Sub(out.StartedAt).Seconds())
	}
	if out.ElapsedSec < 0 {
		out.ElapsedSec = 0
	}
	return out
}

func (m *TaskManager) RunningCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	cnt := 0
	for _, t := range m.tasks {
		if t.info.Status == "running" {
			cnt++
		}
	}
	return cnt
}

func (m *TaskManager) List(includeRecent bool) []TaskInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []TaskInfo
	for i := len(m.order) - 1; i >= 0; i-- {
		t, ok := m.tasks[m.order[i]]
		if !ok {
			continue
		}
		if !includeRecent && t.info.Status != "running" {
			continue
		}
		out = append(out, cloneTaskInfo(t.info))
		if includeRecent && len(out) >= 12 {
			break
		}
	}
	return out
}

func (m *TaskManager) Get(id string) (TaskInfo, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[strings.TrimSpace(id)]
	if !ok {
		return TaskInfo{}, false
	}
	return cloneTaskInfo(t.info), true
}

func (m *TaskManager) Cancel(id string) (int, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return 0, fmt.Errorf("task_id must not be empty")
	}
	m.mu.Lock()
	var cancelled []context.CancelFunc
	now := time.Now()
	for _, tid := range m.order {
		if id != "all" && tid != id {
			continue
		}
		t, ok := m.tasks[tid]
		if !ok || t.info.Status != "running" {
			continue
		}
		t.info.Status = "cancelled"
		t.info.Progress = "已手动取消"
		t.info.UpdatedAt = now
		t.info.FinishedAt = &now
		if t.cancel != nil {
			cancelled = append(cancelled, t.cancel)
		}
	}
	if len(cancelled) > 0 {
		m.saveLocked()
	}
	m.mu.Unlock()

	for _, fn := range cancelled {
		fn()
	}
	if len(cancelled) == 0 && id != "all" {
		if _, exists := m.Get(id); !exists {
			return 0, fmt.Errorf("task %q not found", id)
		}
	}
	return len(cancelled), nil
}

// Steer sends a live correction or extra instruction to a running background task.
func (m *TaskManager) Steer(id, instruction string) error {
	id = strings.TrimSpace(id)
	instruction = strings.TrimSpace(instruction)
	if id == "" || instruction == "" {
		return fmt.Errorf("task_id and instruction must not be empty")
	}
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("task %q not found", id)
	}
	if t.info.Status != "running" {
		st := t.info.Status
		m.mu.Unlock()
		return fmt.Errorf("task %q is not running (status=%s)", id, st)
	}
	t.pushSteer(instruction)
	t.info.Progress = "收到新指令：" + truncateRunes(instruction, 40)
	t.info.UpdatedAt = time.Now()
	t.info.Milestones = append(t.info.Milestones, "↪ 纠偏: "+truncateRunes(instruction, 80))
	if len(t.info.Milestones) > 8 {
		t.info.Milestones = t.info.Milestones[len(t.info.Milestones)-8:]
	}
	m.saveLocked()
	m.mu.Unlock()
	return nil
}

func (m *TaskManager) Start(ag *Agent, req StartTaskRequest) (TaskInfo, error) {
	goal := strings.TrimSpace(req.Goal)
	if goal == "" {
		return TaskInfo{}, fmt.Errorf("goal must not be empty")
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = truncateRunes(goal, 28)
	}
	originChannel := strings.TrimSpace(req.OriginChannel)
	if originChannel == "" {
		originChannel = "webui"
	}
	originChatID := strings.TrimSpace(req.OriginChatID)
	originChatKey := strings.TrimSpace(req.OriginChatKey)
	if originChatKey == "" {
		originChatKey = ag.ChatKey(originChannel, originChatID)
	}
	maxTurns := req.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 80
	}

	m.mu.Lock()
	running := 0
	for _, t := range m.tasks {
		if t.info.Status == "running" {
			running++
		}
	}
	if running >= m.maxConcurrent {
		m.mu.Unlock()
		return TaskInfo{}, fmt.Errorf("too many concurrent background tasks (%d/%d running)", running, m.maxConcurrent)
	}

	m.nextSeq++
	id := fmt.Sprintf("t-%d", m.nextSeq)
	now := time.Now()
	taskCtx, cancel := context.WithTimeout(ag.getRuntimeCtx(), m.taskTimeout)
	taskCtx = tools.WithReplyTarget(taskCtx, originChannel, originChatID)

	modelOverride := strings.TrimSpace(req.Model)
	if modelOverride == "" {
		modelOverride = ag.store.ModelOverride(originChatKey)
	}

	mt := &managedTask{
		info: TaskInfo{
			ID:            id,
			Title:         title,
			Goal:          goal,
			Status:        "running",
			Progress:      "已启动，准备执行…",
			OriginChannel: originChannel,
			OriginChatID:  originChatID,
			OriginChatKey: originChatKey,
			Model:         modelOverride,
			StartedAt:     now,
			UpdatedAt:     now,
		},
		cancel: cancel,
	}
	m.tasks[id] = mt
	m.order = append(m.order, id)
	m.saveLocked()
	snapshot := cloneTaskInfo(mt.info)
	m.mu.Unlock()

	ag.broadcast(UIEvent{Type: "tasks", Tasks: m.List(true)})

	// Capture a compact read-only snapshot of recent conversation context without holding ChatLock.
	contextBlock := buildRecentContextSnapshot(ag, originChatKey, 6, 2000)
	promptText := goal
	if contextBlock != "" {
		promptText = "<recent_conversation_context>\n" + contextBlock + "\n</recent_conversation_context>\n\n[后台任务目标]\n" + goal
	}

	go func() {
		defer cancel()
		sessID := "task_" + id
		history := []session.Message{
			{
				Role:      "user",
				Channel:   "task",
				TaskID:    id,
				Content:   promptText,
				Timestamp: time.Now(),
			},
		}
		_ = ag.store.AppendContextOnly(sessID, history[0])

		var pushMu sync.Mutex
		var lastPushAt time.Time
		var lastPushText string
		pushCount := 0
		commentaryPushes := 0
		hasPushedPlan := false
		lastPlanDone := -1
		excludeTools := []string{"task_start"}
		if len(req.ExcludeTools) > 0 {
			excludeTools = append([]string(nil), req.ExcludeTools...)
		}
		sysExtra := fmt.Sprintf(
			"你正在后台独立任务 #%s（%s）中执行。请专注完成该目标；若是多步任务请用 update_plan 拆解并实时打勾；如需发送图片/文件，可调用 send_media（已自动绑定来源通道 %s）。完成后直接给出清晰简洁的最终结果。",
			id, title, originChannel,
		)
		if strings.TrimSpace(req.SystemExtra) != "" {
			sysExtra += "\n\n" + strings.TrimSpace(req.SystemExtra)
		}
		reply, _, _, _, hitMaxTurns, err := ag.runLoop(taskCtx, sessID, sessID, "task", originChatID, history, maxTurns, loopOptions{
			persistLive:   true,
			excludeTools:  excludeTools,
			modelOverride: modelOverride,
			systemExtra:   sysExtra,
			drainSteer:    mt.drainSteer,
			tryFinish:     mt.drainSteer,
			onProgressEvent: func(ev ProgressEvent) {
				var startedAt time.Time
				m.mu.Lock()
				if cur, ok := m.tasks[id]; ok && cur.info.Status == "running" {
					startedAt = cur.info.StartedAt
					cur.info.UpdatedAt = time.Now()
					switch ev.Kind {
					case "plan":
						if ev.Plan != nil {
							cur.info.Plan = ClonePlan(ev.Plan)
							done, total := PlanDoneCount(*ev.Plan)
							activeStep := ""
							for _, st := range ev.Plan.Steps {
								if st.Status == "in_progress" {
									activeStep = st.Title
									break
								}
							}
							if activeStep != "" {
								cur.info.Progress = fmt.Sprintf("📋 %d/%d · %s", done, total, activeStep)
							} else {
								cur.info.Progress = fmt.Sprintf("📋 %d/%d", done, total)
							}
							if ev.Plan.Note != "" {
								cur.info.Milestones = append(cur.info.Milestones, ev.Plan.Note)
								if len(cur.info.Milestones) > 8 {
									cur.info.Milestones = cur.info.Milestones[len(cur.info.Milestones)-8:]
								}
							}
						}
					case "commentary":
						if ev.Commentary != "" {
							cur.info.Progress = ev.Commentary
							cur.info.Milestones = append(cur.info.Milestones, ev.Commentary)
							if len(cur.info.Milestones) > 8 {
								cur.info.Milestones = cur.info.Milestones[len(cur.info.Milestones)-8:]
							}
						}
					case "tool":
						if ev.ToolLine != "" {
							cur.info.Progress = ev.ToolLine
						}
					}
					m.saveLocked()
				}
				m.mu.Unlock()
				ag.broadcast(UIEvent{Type: "tasks", Tasks: m.List(true)})

				if originChannel != "weixin" && originChannel != "feishu" {
					return
				}
				ag.mu.RLock()
				router := ag.deliveryRouter
				ag.mu.RUnlock()
				if router == nil {
					return
				}

				var msgToSend string
				pushMu.Lock()
				now := time.Now()
				switch ev.Kind {
				case "plan":
					if ev.Plan != nil {
						done, total := PlanDoneCount(*ev.Plan)
						if pushCount < 6 && (!hasPushedPlan || (done > lastPlanDone && done < total && now.Sub(lastPushAt) >= 1500*time.Millisecond)) {
							hasPushedPlan = true
							lastPlanDone = done
							pushCount++
							lastPushAt = now
							msgToSend = fmt.Sprintf("⏳【后台任务 · %s】(#%s)\n%s", title, id, ev.Formatted)
						}
					}
				case "commentary":
					if ev.Commentary != "" && commentaryPushes < 3 && (lastPushAt.IsZero() || now.Sub(lastPushAt) >= 6*time.Second) {
						commentaryPushes++
						pushCount++
						lastPushAt = now
						msgToSend = fmt.Sprintf("⏳【后台进展 · %s】(#%s)\n👉 %s", title, id, ev.Commentary)
					}
				case "tool":
					if pushCount == 0 && !startedAt.IsZero() && now.Sub(startedAt) >= 15*time.Second && (lastPushAt.IsZero() || now.Sub(lastPushAt) >= 25*time.Second) {
						pushCount++
						lastPushAt = now
						msgToSend = fmt.Sprintf("⏳【后台进展 · %s】(#%s)\n%s", title, id, ev.ToolLine)
					}
				}
				if msgToSend != "" && msgToSend == lastPushText {
					msgToSend = ""
				} else if msgToSend != "" {
					lastPushText = msgToSend
				}
				pushMu.Unlock()

				if msgToSend != "" {
					pushCtx, cancelPush := context.WithTimeout(ag.getRuntimeCtx(), 10*time.Second)
					_ = router.SendText(pushCtx, originChannel, originChatID, msgToSend)
					cancelPush()
				}
			},
		})

		finishedAt := time.Now()
		var finalInfo TaskInfo
		var shouldNotify bool

		m.mu.Lock()
		if cur, ok := m.tasks[id]; ok {
			if cur.info.Status == "cancelled" {
				finalInfo = cloneTaskInfo(cur.info)
				shouldNotify = false
			} else {
				cur.info.UpdatedAt = finishedAt
				cur.info.FinishedAt = &finishedAt
				if err != nil {
					cur.info.Status = "failed"
					cur.info.Error = err.Error()
					cur.info.Progress = "执行失败"
				} else if hitMaxTurns {
					cur.info.Status = "max_turns"
					cur.info.Result = strings.TrimSpace(reply)
					cur.info.Progress = "已达轮数上限（已汇总）"
				} else {
					cur.info.Status = "done"
					AutoCompleteFinalStep(cur.info.Plan)
					cur.info.Result = strings.TrimSpace(reply)
					cur.info.Progress = "已完成"
				}
				m.saveLocked()
				finalInfo = cloneTaskInfo(cur.info)
				shouldNotify = true
			}
		}
		m.mu.Unlock()

		ag.broadcast(UIEvent{Type: "tasks", Tasks: m.List(true)})

		if shouldNotify {
			dur := finishedAt.Sub(finalInfo.StartedAt).Round(time.Second)
			var labeled string
			if finalInfo.Status == "failed" {
				labeled = fmt.Sprintf("❌ 【后台失败 · %s】(#%s, 耗时 %s)\n%s", finalInfo.Title, finalInfo.ID, dur, finalInfo.Error)
			} else if finalInfo.Status == "max_turns" {
				res := finalInfo.Result
				if res == "" {
					res = "（已达轮数上限，无文本输出）"
				}
				if finalInfo.Plan != nil && !strings.Contains(res, "📋 ") {
					res = FormatPlanTextNoNote(*finalInfo.Plan) + "\n\n" + res
				}
				labeled = fmt.Sprintf("⚠️ 【后台达上限 · %s】(#%s, 耗时 %s)\n%s", finalInfo.Title, finalInfo.ID, dur, res)
			} else {
				res := finalInfo.Result
				if res == "" {
					res = "（已完成，无文本输出）"
				}
				if finalInfo.Plan != nil && !strings.Contains(res, "📋 ") {
					res = FormatPlanTextNoNote(*finalInfo.Plan) + "\n\n" + res
				}
				labeled = fmt.Sprintf("✅ 【后台完成 · %s】(#%s, 耗时 %s)\n%s", finalInfo.Title, finalInfo.ID, dur, res)
			}
			ag.onBackgroundTaskFinished(finalInfo, labeled)
		}
	}()

	return snapshot, nil
}

func (m *TaskManager) FormatPromptSnapshot() string {
	list := m.List(true)
	if len(list) == 0 {
		return ""
	}
	var running, recent []string
	for _, t := range list {
		switch t.Status {
		case "running":
			prog := t.Progress
			if prog == "" {
				prog = "运行中"
			}
			running = append(running, fmt.Sprintf("- #%s [%s] (%ds): %s", t.ID, t.Title, t.ElapsedSec, prog))
		case "done", "failed", "cancelled":
			if time.Since(t.UpdatedAt) <= 30*time.Minute && len(recent) < 3 {
				recent = append(recent, fmt.Sprintf("- #%s [%s] -> %s", t.ID, t.Title, t.Status))
			}
		}
	}
	if len(running) == 0 && len(recent) == 0 {
		return ""
	}
	var sb strings.Builder
	if len(running) > 0 {
		sb.WriteString("正在后台运行的任务：\n")
		sb.WriteString(strings.Join(running, "\n"))
		sb.WriteByte('\n')
	}
	if len(recent) > 0 {
		sb.WriteString("最近刚结束的后台任务：\n")
		sb.WriteString(strings.Join(recent, "\n"))
		sb.WriteByte('\n')
	}
	return strings.TrimSpace(sb.String())
}

func buildRecentContextSnapshot(ag *Agent, chatKey string, maxMsgs, maxChars int) string {
	sessID := ag.store.ActiveSessionID(chatKey)
	msgs, err := ag.store.LoadTimeline(sessID, maxMsgs)
	if err != nil || len(msgs) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, m := range msgs {
		if m.EventType == "compaction" || strings.TrimSpace(m.Content) == "" {
			continue
		}
		line := fmt.Sprintf("[%s/%s] %s\n", m.Role, m.Channel, truncateRunes(strings.TrimSpace(m.Content), 360))
		if sb.Len()+len(line) > maxChars {
			break
		}
		sb.WriteString(line)
	}
	return strings.TrimSpace(sb.String())
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(r[:maxRunes])
	}
	return string(r[:maxRunes-3]) + "..."
}

// --- Task Tools ---

type TaskStartTool struct {
	ag *Agent
}

func (t *TaskStartTool) Name() string { return "task_start" }
func (t *TaskStartTool) Description() string {
	return "Start an isolated background task immediately without blocking the foreground chat. When finished, the result is pushed back to the user automatically."
}
func (t *TaskStartTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"title":     map[string]any{"type": "string", "description": "Short human-readable task title (2-12 words)"},
			"goal":      map[string]any{"type": "string", "description": "Complete self-contained instructions and expected deliverable"},
			"max_turns": map[string]any{"type": "integer", "description": "Optional max tool-loop turns (default 80)"},
			"model":     map[string]any{"type": "string", "description": "Optional model override for this task"},
		},
		"required": []string{"title", "goal"},
	}
}
func (t *TaskStartTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Title    string `json:"title"`
		Goal     string `json:"goal"`
		MaxTurns int    `json:"max_turns"`
		Model    string `json:"model"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	tgt := tools.ReplyTargetFromContext(ctx)
	ch := strings.TrimSpace(tgt.Channel)
	if ch == "" {
		ch = "webui"
	}
	chatID := strings.TrimSpace(tgt.ChatID)
	if chatID == "" && ch == "webui" {
		chatID = "desktop"
	}
	info, err := t.ag.taskMgr.Start(t.ag, StartTaskRequest{
		Title:         args.Title,
		Goal:          args.Goal,
		MaxTurns:      args.MaxTurns,
		Model:         args.Model,
		OriginChannel: ch,
		OriginChatID:  chatID,
		OriginChatKey: t.ag.ChatKey(ch, chatID),
	})
	if err != nil {
		return "", err
	}
	log.Printf("[task] started #%s (%s) origin=%s", info.ID, info.Title, info.OriginChannel)
	return fmt.Sprintf("已启动后台任务 #%s「%s」（来源通道: %s）。请用一句简短的话告诉用户已转入后台执行，完成后会自动推送结果。", info.ID, info.Title, info.OriginChannel), nil
}

type TaskListTool struct {
	ag *Agent
}

func (t *TaskListTool) Name() string { return "task_list" }
func (t *TaskListTool) Description() string {
	return "List currently running and recent background tasks with status and progress."
}
func (t *TaskListTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"include_recent": map[string]any{"type": "boolean", "description": "Include recently completed/failed tasks (default true)"},
		},
	}
}
func (t *TaskListTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		IncludeRecent *bool `json:"include_recent"`
	}
	_ = json.Unmarshal(raw, &args)
	inc := true
	if args.IncludeRecent != nil {
		inc = *args.IncludeRecent
	}
	list := t.ag.taskMgr.List(inc)
	if len(list) == 0 {
		return "当前没有后台任务。", nil
	}
	var sb strings.Builder
	for _, item := range list {
		sb.WriteString(fmt.Sprintf("- #%s「%s」[%s, %ds] %s\n", item.ID, item.Title, item.Status, item.ElapsedSec, item.Progress))
	}
	return strings.TrimSpace(sb.String()), nil
}

type TaskStatusTool struct {
	ag *Agent
}

func (t *TaskStatusTool) Name() string { return "task_status" }
func (t *TaskStatusTool) Description() string {
	return "Get detailed status, milestones, and output of a specific background task by ID."
}
func (t *TaskStatusTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"task_id": map[string]any{"type": "string", "description": "Task ID such as t-1"},
		},
		"required": []string{"task_id"},
	}
}
func (t *TaskStatusTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	info, ok := t.ag.taskMgr.Get(args.TaskID)
	if !ok {
		return fmt.Sprintf("未找到任务 %q", args.TaskID), nil
	}
	b, _ := json.MarshalIndent(info, "", "  ")
	return string(b), nil
}

type TaskCancelTool struct {
	ag *Agent
}

func (t *TaskCancelTool) Name() string { return "task_cancel" }
func (t *TaskCancelTool) Description() string {
	return "Cancel a running background task by ID, or pass 'all' to cancel all running background tasks."
}
func (t *TaskCancelTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"task_id": map[string]any{"type": "string", "description": "Task ID (e.g. t-1) or 'all'"},
		},
		"required": []string{"task_id"},
	}
}
func (t *TaskCancelTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	n, err := t.ag.taskMgr.Cancel(args.TaskID)
	if err != nil {
		return "", err
	}
	t.ag.broadcast(UIEvent{Type: "tasks", Tasks: t.ag.ListTasks()})
	if n == 0 {
		return fmt.Sprintf("没有正在运行的任务需要取消（%s）。", args.TaskID), nil
	}
	return fmt.Sprintf("已取消 %d 个后台任务。", n), nil
}

type TaskSteerTool struct {
	ag *Agent
}

func (t *TaskSteerTool) Name() string { return "task_steer" }
func (t *TaskSteerTool) Description() string {
	return "Send a live correction or updated requirement to a running background task instead of spawning a duplicate task."
}
func (t *TaskSteerTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"task_id":     map[string]any{"type": "string", "description": "Running task ID (e.g. t-1)"},
			"instruction": map[string]any{"type": "string", "description": "Clear correction or additional requirement for the task"},
		},
		"required": []string{"task_id", "instruction"},
	}
}
func (t *TaskSteerTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		TaskID      string `json:"task_id"`
		Instruction string `json:"instruction"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if err := t.ag.taskMgr.Steer(args.TaskID, args.Instruction); err != nil {
		return "", err
	}
	t.ag.broadcast(UIEvent{Type: "tasks", Tasks: t.ag.ListTasks()})
	return fmt.Sprintf("已向后台任务 #%s 发送纠偏指令，它会在下一步立刻按新要求调整。", strings.TrimSpace(args.TaskID)), nil
}
