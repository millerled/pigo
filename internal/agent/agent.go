package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/millerled/pigo/internal/config"
	"github.com/millerled/pigo/internal/cron"
	"github.com/millerled/pigo/internal/llm"
	"github.com/millerled/pigo/internal/mcp"
	"github.com/millerled/pigo/internal/memory"
	"github.com/millerled/pigo/internal/session"
	"github.com/millerled/pigo/internal/skills"
	"github.com/millerled/pigo/internal/tools"
	"github.com/millerled/pigo/internal/usage"
)

type IncomingMessage struct {
	Channel   string
	ChatID    string
	UserID    string
	Text       string
	MediaInfo  string
	ImagePaths []string
	OnDelta    func(string)
	// OnProgress receives short, human-readable status lines when the agent
	// starts a batch of tool calls (used by IM channels to show what it is doing).
	OnProgress      func(string)
	OnProgressEvent func(ProgressEvent)
}

type UIEvent struct {
	Type            string          `json:"type"`
	Message         session.Message `json:"message,omitempty"`
	EstimatedTokens int             `json:"estimated_tokens,omitempty"`
	Tasks           []TaskInfo      `json:"tasks,omitempty"`
}

type activeTurn struct {
	ID         string
	ChatKey    string
	Channel    string
	Preview    string
	Progress   string
	StartedAt  time.Time
	Overlapped bool
}

type steerItem struct {
	Text       string
	ImagePaths []string
}

type fgState struct {
	mu         sync.Mutex
	running    bool
	turnID     string
	channel    string
	chatID     string
	preview    string
	progress   string
	startedAt  time.Time
	cancel     context.CancelFunc
	steerInbox []steerItem
}

type loopOptions struct {
	persistLive     bool
	excludeTools    []string
	modelOverride   string
	systemExtra     string
	onDelta         func(string)
	onProgress      func(string)
	onProgressEvent func(ProgressEvent)
	drainSteer      func() []steerItem
	tryFinish       func() []steerItem
}

func buildSteerMessage(channel string, items []steerItem) session.Message {
	var texts []string
	var imgs []string
	for _, it := range items {
		if s := strings.TrimSpace(it.Text); s != "" {
			texts = append(texts, s)
		}
		if len(it.ImagePaths) > 0 {
			imgs = append(imgs, it.ImagePaths...)
		}
	}
	content := "[用户中途补充/纠偏]"
	if len(texts) > 0 {
		content += "\n" + strings.Join(texts, "\n")
	}
	return session.Message{
		Role:       "user",
		Channel:    channel,
		Content:    content,
		ImagePaths: imgs,
		Timestamp:  time.Now(),
	}
}

type Agent struct {
	mu             sync.RWMutex
	cfg            *config.Config
	store          *session.Store
	registry       *tools.Registry
	memLoader      *memory.Loader
	mcpMgr         *mcp.Manager
	cronSched      *cron.Scheduler
	skills         []skills.Skill
	usageLedger    *usage.Ledger
	startedAt      time.Time
	runtimeCtx     context.Context
	deliveryRouter DeliveryRouter
	taskMgr        *TaskManager

	agentPromptMod time.Time
	agentPromptTxt string
	skillsScanAt   time.Time

	modelsCacheAt time.Time
	modelsCache   []string

	subMu sync.Mutex
	subs  map[chan UIEvent]struct{}

	turnMu      sync.Mutex
	nextTurnSeq int
	activeTurns map[string]*activeTurn
	fgStates    map[string]*fgState
}

func New(
	cfg *config.Config,
	store *session.Store,
	registry *tools.Registry,
	memLoader *memory.Loader,
	mcpMgr *mcp.Manager,
	cronSched *cron.Scheduler,
	discoveredSkills []skills.Skill,
) *Agent {
	a := &Agent{
		cfg:          cfg,
		store:        store,
		registry:     registry,
		memLoader:    memLoader,
		mcpMgr:       mcpMgr,
		cronSched:    cronSched,
		skills:       discoveredSkills,
		usageLedger:  usage.NewLedger(cfg.HomeDir),
		startedAt:    time.Now(),
		runtimeCtx:   context.Background(),
		taskMgr:      NewTaskManager(cfg.HomeDir),
		skillsScanAt: time.Now(),
		subs:         make(map[chan UIEvent]struct{}),
		activeTurns:  make(map[string]*activeTurn),
		fgStates:     make(map[string]*fgState),
	}
	registry.Register(&SubagentTool{parent: a})
	registry.Register(&UpdatePlanTool{})
	registry.Register(&TaskStartTool{ag: a})
	registry.Register(&TaskListTool{ag: a})
	registry.Register(&TaskStatusTool{ag: a})
	registry.Register(&TaskCancelTool{ag: a})
	registry.Register(&TaskSteerTool{ag: a})
	registry.Register(&SelfImproveCodeTool{ag: a})
	registry.Register(&SkillSearchTool{ag: a})
	registry.Register(&InspectImageTool{ag: a})
	return a
}

func (a *Agent) getFGState(chatKey string) *fgState {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	if a.fgStates == nil {
		a.fgStates = make(map[string]*fgState)
	}
	st, ok := a.fgStates[chatKey]
	if !ok {
		st = &fgState{}
		a.fgStates[chatKey] = st
	}
	return st
}

func isImmediateStopCommand(text string) bool {
	s := strings.ToLower(strings.TrimSpace(text))
	switch s {
	case "停", "停止", "别做了", "取消", "不用做了", "停下", "stop", "cancel":
		return true
	}
	return false
}

func sanitizeProducedForContext(produced []session.Message) []session.Message {
	const maxToolBytes = 2400
	out := make([]session.Message, len(produced))
	for i, m := range produced {
		out[i] = m
		if m.Role == "tool" && m.Name != "send_media" && len(m.Content) > maxToolBytes {
			// Cut safely on a UTF-8 boundary
			cut := maxToolBytes
			for cut > 0 && (m.Content[cut]&0xC0) == 0x80 {
				cut--
			}
			out[i].Content = m.Content[:cut] + "\n... [trimmed for context hygiene]"
		}
	}
	return out
}

func (a *Agent) SetRuntimeContext(ctx context.Context) {
	if ctx == nil {
		return
	}
	a.mu.Lock()
	a.runtimeCtx = ctx
	a.mu.Unlock()
}

func (a *Agent) getRuntimeCtx() context.Context {
	a.mu.RLock()
	ctx := a.runtimeCtx
	a.mu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (a *Agent) SetDeliveryRouter(r DeliveryRouter) {
	a.mu.Lock()
	a.deliveryRouter = r
	a.mu.Unlock()
}

func (a *Agent) ListTasks() []TaskInfo {
	if a.taskMgr == nil {
		return nil
	}
	return a.taskMgr.List(true)
}

func (a *Agent) CancelTask(id string) (int, error) {
	if a.taskMgr == nil {
		return 0, fmt.Errorf("task manager unavailable")
	}
	n, err := a.taskMgr.Cancel(id)
	a.broadcast(UIEvent{Type: "tasks", Tasks: a.ListTasks()})
	return n, err
}

func (a *Agent) RunningTasksCount() int {
	if a.taskMgr == nil {
		return 0
	}
	return a.taskMgr.RunningCount()
}

func (a *Agent) ActiveTurnCount(chatKey string) int {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	cnt := 0
	for _, t := range a.activeTurns {
		if t.ChatKey == chatKey {
			cnt++
		}
	}
	return cnt
}

func (a *Agent) registerActiveTurn(chatKey, channel, preview string) string {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	a.nextTurnSeq++
	id := fmt.Sprintf("fg-%d", a.nextTurnSeq)
	overlapped := false
	for _, t := range a.activeTurns {
		if t.ChatKey == chatKey {
			t.Overlapped = true
			overlapped = true
		}
	}
	a.activeTurns[id] = &activeTurn{
		ID:         id,
		ChatKey:    chatKey,
		Channel:    channel,
		Preview:    preview,
		StartedAt:  time.Now(),
		Overlapped: overlapped,
	}
	return id
}

func (a *Agent) updateActiveTurnProgress(turnID, progress string) {
	if turnID == "" || progress == "" {
		return
	}
	a.turnMu.Lock()
	if t, ok := a.activeTurns[turnID]; ok {
		t.Progress = progress
	}
	a.turnMu.Unlock()
}

func (a *Agent) unregisterActiveTurn(turnID string) (bool, string) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	t, ok := a.activeTurns[turnID]
	if !ok {
		return false, ""
	}
	delete(a.activeTurns, turnID)
	return t.Overlapped, t.Preview
}

func (a *Agent) markActiveTurnsOverlapped(chatKey string) {
	a.turnMu.Lock()
	for _, t := range a.activeTurns {
		if t.ChatKey == chatKey {
			t.Overlapped = true
		}
	}
	a.turnMu.Unlock()
}

func (a *Agent) formatParallelSnapshot(chatKey, excludeTurnID string) string {
	var parts []string
	if a.taskMgr != nil {
		if snap := a.taskMgr.FormatPromptSnapshot(); snap != "" {
			parts = append(parts, snap)
		}
	}
	a.turnMu.Lock()
	var fgLines []string
	for _, t := range a.activeTurns {
		if t.ID == excludeTurnID || t.ChatKey != chatKey {
			continue
		}
		line := fmt.Sprintf("- [%s] 「%s」(%ds)", t.Channel, t.Preview, int(time.Since(t.StartedAt).Seconds()))
		if t.Progress != "" {
			line += " · " + t.Progress
		}
		fgLines = append(fgLines, line)
	}
	a.turnMu.Unlock()
	if len(fgLines) > 0 {
		parts = append(parts, "当前同窗口并行处理中的其他前台问题：\n"+strings.Join(fgLines, "\n"))
	}
	if len(parts) == 0 {
		return ""
	}
	if a.taskMgr != nil && a.taskMgr.RunningCount() > 0 {
		parts = append(parts, "调度提示：如果用户是在给正在运行的后台任务补充条件或纠偏，请调用 task_steer(task_id, instruction)（或 task_cancel），不要另开重复任务。")
	}
	return "<live_parallel_state>\n" + strings.Join(parts, "\n\n") + "\n</live_parallel_state>"
}

func (a *Agent) onBackgroundTaskFinished(info TaskInfo, labeledMsg string) {
	chatKey := info.OriginChatKey
	if chatKey == "" {
		chatKey = "main"
	}
	a.markActiveTurnsOverlapped(chatKey)

	summaryBody := info.Result
	if info.Status == "failed" {
		summaryBody = "失败原因：" + info.Error
	}
	summaryBody = truncateRunes(summaryBody, 2500)

	now := time.Now()
	var deliveryErr error
	a.mu.RLock()
	router := a.deliveryRouter
	a.mu.RUnlock()
	if router != nil && (info.OriginChannel == "weixin" || info.OriginChannel == "feishu") {
		sendCtx, cancel := context.WithTimeout(a.getRuntimeCtx(), 25*time.Second)
		deliveryErr = router.SendText(sendCtx, info.OriginChannel, info.OriginChatID, labeledMsg)
		cancel()
		if deliveryErr != nil {
			log.Printf("[tasks] delivery failed for #%s (%s): %v", info.ID, info.OriginChannel, deliveryErr)
		}
	}

	lk := a.store.ChatLock(chatKey)
	lk.Lock()
	sessID := a.store.ActiveSessionID(chatKey)
	outcomeWord := "已完成"
	if info.Status == "failed" {
		outcomeWord = "执行失败"
	} else if info.Status == "max_turns" {
		outcomeWord = "已达轮数上限并汇总"
	}
	var sysNote, assistantNote string
	if deliveryErr != nil {
		sysNote = fmt.Sprintf("[系统回执 · 后台任务 #%s「%s」%s，但推送至 %s 失败（%v），结果已保存在本地]\n%s", info.ID, info.Title, outcomeWord, info.OriginChannel, deliveryErr, summaryBody)
		assistantNote = fmt.Sprintf("已记录后台任务 #%s「%s」的结果（%s），但推送至 %s 失败。", info.ID, info.Title, outcomeWord, info.OriginChannel)
	} else {
		sysNote = fmt.Sprintf("[系统回执 · 后台任务 #%s「%s」%s并推送至 %s]\n%s", info.ID, info.Title, outcomeWord, info.OriginChannel, summaryBody)
		assistantNote = fmt.Sprintf("已记录后台任务 #%s「%s」的结果并同步给用户。", info.ID, info.Title)
	}
	ctxPair := []session.Message{
		{
			Role:      "user",
			Channel:   "task",
			TaskID:    info.ID,
			Content:   sysNote,
			Timestamp: now,
		},
		{
			Role:      "assistant",
			Channel:   "task",
			TaskID:    info.ID,
			Content:   assistantNote,
			Timestamp: now.Add(time.Millisecond),
		},
	}
	_ = a.store.AppendContextOnly(sessID, ctxPair...)

	tlMsg := session.Message{
		Role:      "assistant",
		Channel:   "task",
		TaskID:    info.ID,
		Plan:      ClonePlan(info.Plan),
		Content:   labeledMsg,
		Timestamp: now,
	}
	if deliveryErr != nil {
		tlMsg.Content += fmt.Sprintf("\n\n（⚠️ 推送至 %s 失败：%v）", info.OriginChannel, deliveryErr)
	}
	_ = a.store.AppendTimelineOnly(sessID, tlMsg)
	a.store.TouchActivity(chatKey, now)
	lk.Unlock()

	a.broadcast(UIEvent{Type: "message", Message: tlMsg})
	a.broadcast(UIEvent{Type: "tasks", Tasks: a.ListTasks()})
}

func (a *Agent) Subscribe() chan UIEvent {
	ch := make(chan UIEvent, 32)
	a.subMu.Lock()
	a.subs[ch] = struct{}{}
	a.subMu.Unlock()
	return ch
}

func (a *Agent) Unsubscribe(ch chan UIEvent) {
	a.subMu.Lock()
	if _, ok := a.subs[ch]; ok {
		delete(a.subs, ch)
		close(ch)
	}
	a.subMu.Unlock()
}

func (a *Agent) broadcast(ev UIEvent) {
	a.subMu.Lock()
	for ch := range a.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	a.subMu.Unlock()
}

func (a *Agent) ChatKey(channel, chatID string) string {
	if a.cfg.Model.IsUnifiedStream() {
		switch channel {
		case "webui", "weixin", "feishu":
			return "main"
		}
	}
	return channel + "_" + chatID
}

// AppendCronTimeline records a cron result into the unified continuous stream and notifies the desktop UI.
func (a *Agent) AppendCronTimeline(jobName, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	chatKey := "main"
	if !a.cfg.Model.IsUnifiedStream() {
		chatKey = "cron_" + jobName
	}
	sessID := a.store.ActiveSessionID(chatKey)
	msg := session.Message{
		Role:      "assistant",
		Channel:   "cron",
		Content:   fmt.Sprintf("**[定时任务 · %s]**\n%s", jobName, strings.TrimSpace(text)),
		Timestamp: time.Now(),
	}
	_ = a.store.AppendTimelineOnly(sessID, msg)
	a.broadcast(UIEvent{Type: "message", Message: msg})
}

// AppendSystemTimeline records a system notice (such as post-restart self-improvement confirmation)
// into the unified timeline and notifies the desktop UI.
func (a *Agent) AppendSystemTimeline(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	chatKey := "main"
	sessID := a.store.ActiveSessionID(chatKey)
	msg := session.Message{
		Role:      "assistant",
		Channel:   "system",
		Content:   strings.TrimSpace(text),
		Timestamp: time.Now(),
	}
	_ = a.store.AppendTimelineOnly(sessID, msg)
	a.broadcast(UIEvent{Type: "message", Message: msg})
}

func (a *Agent) HandleMessage(ctx context.Context, msg IncomingMessage) (string, error) {
	chatKey := a.ChatKey(msg.Channel, msg.ChatID)

	text := strings.TrimSpace(msg.Text)
	if msg.MediaInfo != "" {
		if text != "" {
			text = msg.MediaInfo + "\n\n" + text
		} else {
			text = msg.MediaInfo
		}
	}
	if text == "" && len(msg.ImagePaths) == 0 {
		return "", nil
	}
	if text == "" {
		text = "请查看用户发送的图片。"
	}

	if strings.HasPrefix(text, "/") {
		if handled, reply := a.handleSlashCommand(ctx, chatKey, text); handled {
			return reply, nil
		}
	}

	// Muse-style live steering / immediate stop when a foreground turn is already active.
	fg := a.getFGState(chatKey)
	fg.mu.Lock()
	if fg.running {
		sameSource := msg.Channel == fg.channel && (fg.chatID == "" || msg.ChatID == fg.chatID)
		if isImmediateStopCommand(text) && sameSource {
			cancelFn := fg.cancel
			fg.mu.Unlock()
			if cancelFn != nil {
				cancelFn()
			}
			return "已停止当前操作，说吧，接下来怎么处理？", nil
		}
		if sameSource && msg.Channel != "cron" {
			fg.steerInbox = append(fg.steerInbox, steerItem{
				Text:       text,
				ImagePaths: append([]string(nil), msg.ImagePaths...),
			})
			fg.mu.Unlock()
			steerMsg := session.Message{
				Role:       "user",
				Channel:    msg.Channel,
				Content:    text,
				ImagePaths: append([]string(nil), msg.ImagePaths...),
				Timestamp:  time.Now(),
			}
			sessID := a.store.ActiveSessionID(chatKey)
			_ = a.store.AppendTimelineOnly(sessID, steerMsg)
			a.store.TouchActivity(chatKey, steerMsg.Timestamp)
			if msg.Channel != "webui" && msg.Channel != "cli" {
				a.broadcast(UIEvent{Type: "message", Message: steerMsg})
			}
			return "", nil
		}
	}
	fg.mu.Unlock()

	// Strict single foreground brain per chatKey (never acquire ChatLock while holding fg.mu).
	lk := a.store.ChatLock(chatKey)
	lk.Lock()
	defer lk.Unlock()

	sessID := a.store.ActiveSessionID(chatKey)
	history, err := a.store.Load(sessID)
	if err != nil {
		return "", err
	}

	// Tier 2+3: Auto-compact cleanly under the single foreground lock.
	estTokens := a.estimateContextTokens(chatKey, msg.Channel, history)
	limitTokens := a.cfg.Model.ContextLimitTokens
	if limitTokens <= 0 {
		limitTokens = 458000
	}
	compactAt := int(float64(limitTokens) * a.cfg.Model.CompactRatio)
	if estTokens >= compactAt && len(history) > a.cfg.Model.KeepRecentMessages {
		if compacted, err := a.runCompactionLocked(ctx, chatKey, sessID, history, fmt.Sprintf("上下文接近 %dk 上限", limitTokens/1000), a.cfg.Model.KeepRecentMessages); err == nil {
			history = compacted
		}
	}

	userMsg := session.Message{
		Role:       "user",
		Channel:    msg.Channel,
		Content:    text,
		ImagePaths: append([]string(nil), msg.ImagePaths...),
		Timestamp:  time.Now(),
	}
	_ = a.store.AppendTimelineOnly(sessID, userMsg)
	a.store.TouchActivity(chatKey, userMsg.Timestamp)
	if msg.Channel != "webui" && msg.Channel != "cli" {
		a.broadcast(UIEvent{Type: "message", Message: userMsg})
	}

	preview := truncateRunes(strings.ReplaceAll(text, "\n", " "), 18)
	turnID := a.registerActiveTurn(chatKey, msg.Channel, preview)
	turnCtx, turnCancel := context.WithCancel(ctx)

	fg.mu.Lock()
	fg.running = true
	fg.turnID = turnID
	fg.channel = msg.Channel
	fg.chatID = msg.ChatID
	fg.preview = preview
	fg.progress = ""
	fg.startedAt = time.Now()
	fg.cancel = turnCancel
	fg.steerInbox = nil
	fg.mu.Unlock()

	defer func() {
		fg.mu.Lock()
		fg.running = false
		fg.chatID = ""
		fg.cancel = nil
		fg.steerInbox = nil
		fg.mu.Unlock()
		turnCancel()
		a.unregisterActiveTurn(turnID)
	}()

	drainSteer := func() []steerItem {
		fg.mu.Lock()
		defer fg.mu.Unlock()
		if len(fg.steerInbox) == 0 {
			return nil
		}
		out := append([]steerItem(nil), fg.steerInbox...)
		fg.steerInbox = nil
		return out
	}
	tryFinish := func() []steerItem {
		fg.mu.Lock()
		defer fg.mu.Unlock()
		if len(fg.steerInbox) > 0 {
			out := append([]steerItem(nil), fg.steerInbox...)
			fg.steerInbox = nil
			return out
		}
		fg.running = false
		fg.chatID = ""
		fg.cancel = nil
		return nil
	}

	snapHistory := make([]session.Message, len(history)+1)
	copy(snapHistory, history)
	snapHistory[len(history)] = userMsg

	wrappedProgress := func(p string) {
		a.updateActiveTurnProgress(turnID, p)
		if msg.OnProgress != nil {
			msg.OnProgress(p)
		}
	}
	wrappedProgressEvent := func(ev ProgressEvent) {
		a.updateActiveTurnProgress(turnID, ev.Formatted)
		if msg.OnProgressEvent != nil {
			msg.OnProgressEvent(ev)
		}
	}
	reply, produced, updates, latestPlan, _, err := a.runLoop(turnCtx, chatKey, sessID, msg.Channel, msg.ChatID, snapHistory, a.cfg.Model.MaxTurns, loopOptions{
		persistLive:     false,
		systemExtra:     a.formatParallelSnapshot(chatKey, turnID),
		onDelta:         msg.OnDelta,
		onProgress:      wrappedProgress,
		onProgressEvent: wrappedProgressEvent,
		drainSteer:      drainSteer,
		tryFinish:       tryFinish,
	})

	overlapped, registeredPreview := a.unregisterActiveTurn(turnID)
	if registeredPreview != "" {
		preview = registeredPreview
	}
	if err != nil {
		if turnCtx.Err() == context.Canceled {
			return "已停止当前操作，说吧，接下来怎么处理？", nil
		}
		return "", err
	}

	var assistantTL session.Message
	var estTok int
	if reply != "" {
		sanitizedProduced := sanitizeProducedForContext(produced)
		toPersist := make([]session.Message, 0, 1+len(sanitizedProduced))
		toPersist = append(toPersist, userMsg)
		toPersist = append(toPersist, sanitizedProduced...)
		if writeErr := a.store.AppendContextOnly(sessID, toPersist...); writeErr != nil {
			return "", writeErr
		}
		assistantTL = session.Message{
			Role:      "assistant",
			Channel:   msg.Channel,
			Content:   reply,
			Plan:      latestPlan,
			Updates:   updates,
			Timestamp: time.Now(),
		}
		if overlapped && preview != "" {
			assistantTL.ReplyTo = preview
		}
		_ = a.store.AppendTimelineOnly(sessID, assistantTL)
		a.store.TouchActivity(chatKey, assistantTL.Timestamp)
		estTok = a.estimateContextTokens(chatKey, msg.Channel, append(snapHistory, sanitizedProduced...))
		if msg.Channel != "webui" && msg.Channel != "cli" {
			a.broadcast(UIEvent{
				Type:            "message",
				Message:         assistantTL,
				EstimatedTokens: estTok,
			})
		}
	}
	if overlapped && preview != "" && reply != "" {
		switch msg.Channel {
		case "weixin":
			if latestPlan != nil && !strings.Contains(reply, "📋 ") {
				return fmt.Sprintf("↩ 回复「%s」：\n%s\n\n%s", preview, FormatPlanTextNoNote(*latestPlan), reply), nil
			}
			return fmt.Sprintf("↩ 回复「%s」：\n%s", preview, reply), nil
		case "feishu":
			return fmt.Sprintf("> ↩ 回复「%s」\n\n%s", preview, reply), nil
		}
	}
	if msg.Channel == "weixin" && latestPlan != nil && reply != "" && !strings.Contains(reply, "📋 ") {
		return FormatPlanTextNoNote(*latestPlan) + "\n\n" + reply, nil
	}
	return reply, nil
}

func (a *Agent) estimateContextTokens(chatKey, channel string, history []session.Message) int {
	est := session.EstimateTokens(history) + session.EstimateTextTokens(a.buildSystemPrompt(channel))
	if last := a.store.GetMeta(chatKey).LastPromptTokens; last > est {
		return last
	}
	return est
}

func (a *Agent) runLoop(
	ctx context.Context,
	chatKey, sessID, channel, chatID string,
	history []session.Message,
	maxTurns int,
	opts loopOptions,
) (string, []session.Message, []string, *session.PlanState, bool, error) {
	// Preserve an already-bound delivery target (e.g. weixin/feishu) across internal roles (task/subagent/cron).
	existingTarget := tools.ReplyTargetFromContext(ctx)
	if existingTarget.Channel == "" || channel == "weixin" || channel == "feishu" || channel == "webui" || channel == "cli" {
		ctx = tools.WithReplyTarget(ctx, channel, chatID)
	}
	var produced []session.Message
	var progMu sync.Mutex
	var updates []string
	var latestPlan *session.PlanState
	var currentTurn int
	var hasPlan bool
	var nonPlanToolTurns int
	var turnsSinceUpdate int
	var turnInterimNote string
	appendUpdate := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if len(updates) > 0 && updates[len(updates)-1] == s {
			return
		}
		if len(updates) < 10 {
			updates = append(updates, s)
		}
	}
	ctx = withPlanCallback(ctx, func(p session.PlanState) {
		progMu.Lock()
		if p.Note == "" && turnInterimNote != "" {
			p.Note = turnInterimNote
		}
		latestPlan = ClonePlan(&p)
		hasPlan = true
		turnsSinceUpdate = 0
		if p.Note != "" {
			appendUpdate(p.Note)
		}
		tNum := currentTurn
		progMu.Unlock()
		if opts.onProgressEvent != nil {
			opts.onProgressEvent(ProgressEvent{
				Turn:       tNum,
				Kind:       "plan",
				Plan:       ClonePlan(&p),
				Commentary: p.Note,
				Formatted:  FormatPlanText(p),
			})
		}
	})
	snapshotProg := func() ([]string, *session.PlanState) {
		progMu.Lock()
		defer progMu.Unlock()
		return append([]string(nil), updates...), ClonePlan(latestPlan)
	}

	a.mu.RLock()
	modelSpec := opts.modelOverride
	if modelSpec == "" {
		modelSpec = a.store.ModelOverride(chatKey)
	}
	pName, prov, modelName, err := a.cfg.ResolveProvider(modelSpec)
	maxTurnsCfg := a.cfg.Model.MaxTurns
	limitTokens := a.cfg.Model.ContextLimitTokens
	microRatio := a.cfg.Model.MicroPruneRatio
	a.mu.RUnlock()
	if err != nil {
		return "", nil, nil, nil, false, err
	}
	client := llm.NewClient(prov)
	toolDefs := a.registry.DefinitionsExcept(opts.excludeTools...)

	if maxTurns <= 0 {
		maxTurns = maxTurnsCfg
	}
	if maxTurns <= 0 {
		maxTurns = 80
	}
	if limitTokens <= 0 {
		limitTokens = 458000
	}
	if microRatio <= 0 {
		microRatio = 0.70
	}

	for turn := 0; turn < maxTurns; turn++ {
		// Tier 1: Zero-LLM micro-pruning of stale tool outputs when >= 70% of 358k
		viewHistory := history
		if a.estimateContextTokens(chatKey, channel, history) >= int(float64(limitTokens)*microRatio) {
			viewHistory = session.MicroPrune(history, 6)
		}

		sysPrompt := a.buildSystemPrompt(channel)
		if opts.systemExtra != "" {
			sysPrompt += "\n\n" + opts.systemExtra
		}
		wireMsgs := buildWireMessages(sysPrompt, viewHistory)

		resp, err := client.Chat(ctx, llm.ChatRequest{
			Model:    modelName,
			Messages: wireMsgs,
			Tools:    toolDefs,
			Stream:   opts.onDelta != nil,
			OnDelta:  opts.onDelta,
		})
		if err != nil {
			uSnap, pSnap := snapshotProg()
			return "", produced, uSnap, pSnap, false, err
		}
		if resp.Usage.PromptTokens > 0 {
			a.store.SetLastPromptTokens(chatKey, resp.Usage.PromptTokens)
		}
		a.recordUsage(channel, pName, modelName, resp.Usage, viewHistory, resp.Content)

		progMu.Lock()
		currentTurn = turn + 1
		turnInterimNote = condenseThought(resp.Content, 180)
		progMu.Unlock()
		for _, ev := range buildTurnProgressEvents(turn+1, resp.Content, resp.ToolCalls) {
			if ev.Kind == "commentary" {
				progMu.Lock()
				appendUpdate(ev.Commentary)
				turnsSinceUpdate = 0
				progMu.Unlock()
				if opts.onProgressEvent != nil {
					opts.onProgressEvent(ev)
				}
			} else if ev.Kind == "tool" {
				if opts.onProgressEvent != nil {
					opts.onProgressEvent(ev)
				}
				if opts.onProgress != nil {
					opts.onProgress(ev.ToolLine)
				}
			}
		}

		assistantMsg := session.Message{
			Role:      "assistant",
			Channel:   channel,
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
			Timestamp: time.Now(),
		}
		if opts.persistLive {
			if err := a.store.AppendContextOnly(sessID, assistantMsg); err != nil {
				uSnap, pSnap := snapshotProg()
				return "", produced, uSnap, pSnap, false, err
			}
		}
		a.store.TouchActivity(chatKey, assistantMsg.Timestamp)
		history = append(history, assistantMsg)
		produced = append(produced, assistantMsg)

		if len(resp.ToolCalls) == 0 {
			if opts.tryFinish != nil {
				if extra := opts.tryFinish(); len(extra) > 0 {
					steerMsg := buildSteerMessage(channel, extra)
					if opts.persistLive {
						_ = a.store.AppendContextOnly(sessID, steerMsg)
					}
					history = append(history, steerMsg)
					produced = append(produced, steerMsg)
					continue
				}
			}
			finalReply := strings.TrimSpace(resp.Content)
			progMu.Lock()
			AutoCompleteFinalStep(latestPlan)
			progMu.Unlock()
			uSnap, pSnap := snapshotProg()
			return finalReply, produced, uSnap, pSnap, false, nil
		}

		// Execute tool calls in parallel
		toolMsgs := make([]session.Message, len(resp.ToolCalls))
		var wg sync.WaitGroup
		for i, tc := range resp.ToolCalls {
			wg.Add(1)
			go func(idx int, call session.ToolCall) {
				defer wg.Done()
				out, execErr := a.registry.Execute(ctx, call.Function.Name, call.Function.Arguments)
				if execErr != nil && out == "" {
					out = "error: " + execErr.Error()
				}
				toolMsgs[idx] = session.Message{
					Role:       "tool",
					ToolCallID: call.ID,
					Name:       call.Function.Name,
					Content:    out,
					Timestamp:  time.Now(),
				}
			}(i, tc)
		}
		wg.Wait()

		if opts.persistLive {
			if err := a.store.AppendContextOnly(sessID, toolMsgs...); err != nil {
				uSnap, pSnap := snapshotProg()
				return "", produced, uSnap, pSnap, false, err
			}
		}
		produced = append(produced, toolMsgs...)

		hasNonPlanTool := false
		for _, tc := range resp.ToolCalls {
			if strings.TrimSpace(tc.Function.Name) != "update_plan" {
				hasNonPlanTool = true
				break
			}
		}
		historyBatch := make([]session.Message, len(toolMsgs))
		copy(historyBatch, toolMsgs)
		if hasNonPlanTool && channel != "cron" && len(historyBatch) > 0 {
			var nudge string
			progMu.Lock()
			nonPlanToolTurns++
			turnsSinceUpdate++
			if !hasPlan && (nonPlanToolTurns == 3 || nonPlanToolTurns == 6) {
				nudge = "\n\n[提示 · 按需拆解] 已连续执行多轮工具。若本轮就能直接给出最终结论则不必建清单；若后续仍有多步工作，请在下一轮调用工具的同时顺带并行调用 update_plan 拆出 3~6 步并在 note 用一句人话同步进展与下一步。"
			} else if hasPlan && turnsSinceUpdate >= 3 {
				turnsSinceUpdate = 0
				nudge = "\n\n[提示 · 同步进度] 若后续仍需继续执行，请在下一轮并行调用 update_plan 把已完成步骤标为 done (☑️) 并在 note 简短同步下一步（若本轮直接收尾回复则无需再调）。"
			}
			if channel != "task" && channel != "cron" && channel != "subagent" && nonPlanToolTurns == 4 {
				nudge += "\n\n[提示 · 释放前台] 前台已连续执行 4 轮工具。若下一轮能收尾请直接回答；若仍需多步操作请尽快调用 task_start 转入后台，避免占用前台。"
			}
			progMu.Unlock()
			if nudge != "" {
				historyBatch[len(historyBatch)-1].Content += nudge
			}
		}
		remaining := maxTurns - 1 - turn
		if len(historyBatch) > 0 && maxTurns >= 3 {
			if remaining == 3 && maxTurns >= 6 {
				historyBatch[len(historyBatch)-1].Content += "\n\n[预算提醒] 仅剩 3 轮工具调用机会。请尽快收敛剩余验证，避免发散探索，准备汇总交付结果。"
			} else if remaining == 1 {
				historyBatch[len(historyBatch)-1].Content += "\n\n[预算提醒] 这是最后 1 轮工具调用机会！请只做最关键的收尾操作，或直接停止调用工具、立刻输出完整结论与已有结果。"
			}
		}
		history = append(history, historyBatch...)

		if opts.drainSteer != nil {
			if extra := opts.drainSteer(); len(extra) > 0 {
				steerMsg := buildSteerMessage(channel, extra)
				if opts.persistLive {
					_ = a.store.AppendContextOnly(sessID, steerMsg)
				}
				history = append(history, steerMsg)
				produced = append(produced, steerMsg)
			}
		}
	}

	uSnap, pSnap := snapshotProg()
	if ctx.Err() != nil {
		return "", produced, uSnap, pSnap, false, ctx.Err()
	}

	viewHistory := history
	if a.estimateContextTokens(chatKey, channel, history) >= int(float64(limitTokens)*microRatio) {
		viewHistory = session.MicroPrune(history, 6)
	}
	sysPrompt := a.buildSystemPrompt(channel)
	if opts.systemExtra != "" {
		sysPrompt += "\n\n" + opts.systemExtra
	}
	wrapMsgs := buildWireMessages(sysPrompt, viewHistory)
	wrapMsgs = append(wrapMsgs, llm.WireMessage{
		Role: "user",
		Content: `[系统提示：已达到本轮最大工具调用上限，工具调用已暂停]
请立刻基于上面已经获取的所有工具结果，直接向用户输出清晰的最终汇报（禁止再调用任何工具）：
1. 直接给出已经查到的核心结论、数据、代码修改或产物路径；
2. 简要列出已完成的部分以及尚未完成的剩余步骤（若有）；
3. 如需继续推进，说明用户回复“继续”即可接续下一步。`,
	})
	wrapResp, wrapErr := client.Chat(ctx, llm.ChatRequest{
		Model:    modelName,
		Messages: wrapMsgs,
		Tools:    nil,
		Stream:   opts.onDelta != nil,
		OnDelta:  opts.onDelta,
	})
	if wrapErr == nil && strings.TrimSpace(wrapResp.Content) != "" {
		a.recordUsage(channel, pName, modelName, wrapResp.Usage, viewHistory, wrapResp.Content)
		finalReply := strings.TrimSpace(wrapResp.Content) + fmt.Sprintf("\n\n> ⚠️ 已达到单轮工具调用上限（%d 轮），以上为基于已获取结果的自动汇总；回复「继续」可接着完成剩余部分。", maxTurns)
		finalMsg := session.Message{
			Role:      "assistant",
			Channel:   channel,
			Content:   finalReply,
			Timestamp: time.Now(),
		}
		if opts.persistLive {
			_ = a.store.AppendContextOnly(sessID, finalMsg)
		}
		a.store.TouchActivity(chatKey, finalMsg.Timestamp)
		produced = append(produced, finalMsg)
		return finalReply, produced, uSnap, pSnap, true, nil
	}

	var parts []string
	if pSnap != nil {
		if formatted := strings.TrimSpace(FormatPlanText(*pSnap)); formatted != "" {
			parts = append(parts, formatted)
		}
	}
	if len(uSnap) > 0 {
		var bullets []string
		for _, u := range uSnap {
			if strings.TrimSpace(u) != "" {
				bullets = append(bullets, "- "+strings.TrimSpace(u))
			}
		}
		if len(bullets) > 0 {
			parts = append(parts, "已记录阶段进展：\n"+strings.Join(bullets, "\n"))
		}
	}
	progMu.Lock()
	interim := strings.TrimSpace(turnInterimNote)
	progMu.Unlock()
	if interim != "" && (len(uSnap) == 0 || uSnap[len(uSnap)-1] != interim) {
		parts = append(parts, "最近进展："+interim)
	}
	footer := fmt.Sprintf("⚠️ 已达到最大工具调用轮数上限（%d 轮），且自动汇总失败。以上为已记录的阶段进展；回复「继续」可接着执行。", maxTurns)
	if len(parts) == 0 && wrapErr != nil {
		footer = fmt.Sprintf("⚠️ 已达到最大工具调用轮数上限（%d 轮），且自动汇总失败（%v）；回复「继续」可接着执行。", maxTurns, wrapErr)
	}
	parts = append(parts, footer)
	finalReply := strings.Join(parts, "\n\n")
	finalMsg := session.Message{
		Role:      "assistant",
		Channel:   channel,
		Content:   finalReply,
		Timestamp: time.Now(),
	}
	if opts.persistLive {
		_ = a.store.AppendContextOnly(sessID, finalMsg)
	}
	a.store.TouchActivity(chatKey, finalMsg.Timestamp)
	produced = append(produced, finalMsg)
	return finalReply, produced, uSnap, pSnap, true, nil
}

func buildWireMessages(sysPrompt string, viewHistory []session.Message) []llm.WireMessage {
	wireMsgs := make([]llm.WireMessage, 0, 1+len(viewHistory))
	wireMsgs = append(wireMsgs, llm.WireMessage{
		Role:    "system",
		Content: sysPrompt,
	})
	// Enable multimodal image payloads only for the 2 most recent user messages with images.
	imageInclude := make([]bool, len(viewHistory))
	imgTurns := 0
	for i := len(viewHistory) - 1; i >= 0 && imgTurns < 2; i-- {
		if viewHistory[i].Role == "user" && len(viewHistory[i].ImagePaths) > 0 {
			imageInclude[i] = true
			imgTurns++
		}
	}
	for i, m := range viewHistory {
		wm := llm.WireMessage{
			Role:       m.Role,
			ToolCalls:  m.ToolCalls,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
		if m.Content != "" || m.Role != "assistant" || len(m.ToolCalls) == 0 {
			wm.Content = buildWireContent(m, imageInclude[i])
		}
		wireMsgs = append(wireMsgs, wm)
	}
	return wireMsgs
}

func imageMIMEFromPath(p string) string {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".bmp":
		return "image/bmp"
	default:
		return ""
	}
}

// buildWireContent converts a session.Message into either a plain string or an
// OpenAI-compatible multimodal content array when includeImages is true.
func buildWireContent(m session.Message, includeImages bool) any {
	if !includeImages || len(m.ImagePaths) == 0 {
		return m.Content
	}
	const maxImages = 4
	const maxImageBytes = 8 * 1024 * 1024
	const maxTotalImageBytes = 16 * 1024 * 1024
	var parts []map[string]any
	if strings.TrimSpace(m.Content) != "" {
		parts = append(parts, map[string]any{
			"type": "text",
			"text": m.Content,
		})
	}
	attached := 0
	var totalBytes int64
	for _, p := range m.ImagePaths {
		if attached >= maxImages {
			break
		}
		mime := imageMIMEFromPath(p)
		if mime == "" {
			continue
		}
		info, err := os.Stat(p)
		if err != nil || info.IsDir() || info.Size() == 0 || info.Size() > maxImageBytes {
			continue
		}
		if totalBytes+info.Size() > maxTotalImageBytes {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		totalBytes += info.Size()
		dataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": dataURL},
		})
		attached++
	}
	if attached == 0 {
		return m.Content
	}
	return parts
}

func (a *Agent) readAgentPrompt() string {
	path := a.cfg.AgentPromptFile
	if path == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return ""
	}
	a.mu.RLock()
	if !a.agentPromptMod.IsZero() && a.agentPromptMod.Equal(info.ModTime()) {
		txt := a.agentPromptTxt
		a.mu.RUnlock()
		return txt
	}
	a.mu.RUnlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	txt := strings.TrimSpace(string(raw))
	a.mu.Lock()
	a.agentPromptMod = info.ModTime()
	a.agentPromptTxt = txt
	a.mu.Unlock()
	return txt
}

func (a *Agent) currentSkills() []skills.Skill {
	a.mu.RLock()
	stale := time.Since(a.skillsScanAt) > 30*time.Second
	cur := a.skills
	a.mu.RUnlock()
	if !stale {
		return cur
	}
	fresh := skills.Discover(a.cfg.Skills.Dirs)
	a.mu.Lock()
	a.skills = fresh
	a.skillsScanAt = time.Now()
	a.mu.Unlock()
	return fresh
}

func (a *Agent) buildSystemPrompt(channel string) string {
	var sb strings.Builder
	// Place stable content first so provider prefix prompt caching (e.g. DeepSeek) hits across turns.
	if customPrompt := a.readAgentPrompt(); customPrompt != "" {
		sb.WriteString(customPrompt)
		sb.WriteString("\n\n")
	} else {
		sb.WriteString("你是用户的个人本地 AI 助手 pigo，运行在 Windows 本机上。\n\n")
	}

	hasMemMCP := a.mcpMgr != nil && a.mcpMgr.HasConnected("personal_memory")
	if a.memLoader != nil {
		if memSection := a.memLoader.BuildPromptSection(hasMemMCP); memSection != "" {
			sb.WriteString(memSection)
			sb.WriteString("\n\n")
		}
	}

	if skIndex := skills.FormatIndex(a.currentSkills()); skIndex != "" {
		sb.WriteString(skIndex)
		sb.WriteString("\n\n")
	}
	if channel != "cron" {
		sb.WriteString(`<execution_protocol>
执行与节奏原则（做好、做快）：
1. 简单任务（1–2 步）：直接完成并回答，不建清单、不拖节奏。
2. 中等任务（2–3 步）：不强拆清单；若中途需继续执行，顺手用 1 句人话同步“查到什么、下一步干嘛”。
3. 复杂任务（>=3 步，如排查修复验证、多文件改造、多工具联动）：调用 update_plan 拆 3–6 步，并与该步骤的工具调用在同一轮并行发出（不单独多占一轮）；每阶段完成时顺带更新打勾（done ☑️）并在 note 告知下一步。
4. 提速原则：无依赖的读/查工具同轮并行调用；慢任务或多项任务用 task_start 派发后台并行。
</execution_protocol>

`)
	}
	sb.WriteString(fmt.Sprintf("当前时间: %s | OS: %s/%s | 工作目录: %s | 当前通道: %s",
		time.Now().Format("2006-01-02 15:04 MST"),
		runtime.GOOS, runtime.GOARCH,
		a.cfg.Tools.Cwd,
		channel,
	))
	return strings.TrimSpace(sb.String())
}

func (a *Agent) summarizeHistory(ctx context.Context, chatKey string, history []session.Message) (string, error) {
	a.mu.RLock()
	pName, prov, modelName, err := a.cfg.ResolveProvider(a.store.ModelOverride(chatKey))
	a.mu.RUnlock()
	if err != nil {
		return "", err
	}
	client := llm.NewClient(prov)
	var sb strings.Builder
	for _, m := range history {
		if m.Role == "tool" {
			if m.Name == "send_media" {
				sb.WriteString(fmt.Sprintf("tool(send_media): %s\n", truncateStr(m.Content, 300)))
			}
			continue
		}
		content := m.Content
		if len(content) > 700 {
			content = content[:700] + "..."
		}
		sb.WriteString(fmt.Sprintf("%s: %s\n", m.Role, content))
	}
	resp, err := client.Chat(ctx, llm.ChatRequest{
		Model: modelName,
		Messages: []llm.WireMessage{
			{
				Role: "system",
				Content: `请将以下对话压缩为结构化接续摘要（不超过 700 字），严格保留这 6 个部分（无内容可简略）：
1. 核心结论与偏好
2. 进行中任务与状态
3. 关键文件路径/命令/事实
4. 已发送给用户的文件路径与唯一有效版本（如有多次发送，注明哪个作废、哪个有效）
5. 重要人物与生活事件
6. 未决问题与下一步`,
			},
			{Role: "user", Content: sb.String()},
		},
	})
	if err != nil {
		return "", err
	}
	a.recordUsage("compact", pName, modelName, resp.Usage, nil, resp.Content)
	return strings.TrimSpace(resp.Content), nil
}

func (a *Agent) handleSlashCommand(ctx context.Context, chatKey, text string) (bool, string) {
	fields := strings.Fields(text)
	cmd := strings.ToLower(fields[0])
	arg := ""
	if len(fields) > 1 {
		arg = strings.TrimSpace(strings.TrimPrefix(text, fields[0]))
	}

	switch cmd {
	case "/help":
		return true, strings.Join([]string{
			"可用指令：",
			"/new — 开启新会话",
			"/resume [id] — 查看或恢复历史会话",
			"/compact — 立即沉淀记忆并压缩上下文",
			"/model [provider/model] — 查看或切换当前会话模型",
			"/tasks — 查看正在运行和最近的后台任务",
			"/cancel <id|all> — 取消后台任务",
			"/status — 查看内存、上下文水位、模型、MCP 与定时任务",
			"/skills — 查看已加载技能",
			"/mcp — 查看 MCP 连接状态",
			"/cron — 查看定时任务",
		}, "\n")

	case "/new":
		lk := a.store.ChatLock(chatKey)
		lk.Lock()
		id := a.store.NewSession(chatKey)
		lk.Unlock()
		return true, fmt.Sprintf("已开启新会话：%s", id)

	case "/resume":
		if arg == "" {
			list := a.store.ListSessions(chatKey, 8)
			if len(list) == 0 {
				return true, "暂无历史会话。"
			}
			var sb strings.Builder
			sb.WriteString("最近会话（发送 `/resume <id>` 切换）：\n")
			for _, s := range list {
				sb.WriteString(fmt.Sprintf("- `%s` (%d条, %s) %s\n", s.ID, s.Messages, s.UpdatedAt.Format("01-02 15:04"), s.Preview))
			}
			return true, strings.TrimSpace(sb.String())
		}
		if err := a.store.Resume(chatKey, arg); err != nil {
			return true, fmt.Sprintf("切换失败：%v", err)
		}
		return true, fmt.Sprintf("已切换到会话：%s", arg)

	case "/compact":
		lk := a.store.ChatLock(chatKey)
		lk.Lock()
		defer lk.Unlock()
		sessID := a.store.ActiveSessionID(chatKey)
		history, err := a.store.Load(sessID)
		if err != nil {
			return true, fmt.Sprintf("读取会话失败：%v", err)
		}
		if len(history) <= 4 {
			return true, fmt.Sprintf("当前会话仅 %d 条消息，无需压缩。", len(history))
		}
		compacted, err := a.runCompactionLocked(ctx, chatKey, sessID, history, "手动触发压缩", a.cfg.Model.KeepRecentMessages)
		if err != nil {
			return true, fmt.Sprintf("压缩失败：%v", err)
		}
		return true, fmt.Sprintf("已沉淀记忆并压缩上下文：%d → %d 条消息。", len(history), len(compacted))

	case "/tasks":
		list := a.ListTasks()
		if len(list) == 0 {
			return true, "当前没有后台任务。"
		}
		var sb strings.Builder
		sb.WriteString("后台任务列表：\n")
		for _, item := range list {
			sb.WriteString(fmt.Sprintf("- #%s「%s」[%s, %ds] %s\n", item.ID, item.Title, item.Status, item.ElapsedSec, item.Progress))
		}
		return true, strings.TrimSpace(sb.String())

	case "/cancel":
		if arg == "" {
			return true, "用法：`/cancel <task_id>` 或 `/cancel all`"
		}
		n, err := a.CancelTask(arg)
		if err != nil {
			return true, fmt.Sprintf("取消失败：%v", err)
		}
		if n == 0 {
			return true, fmt.Sprintf("没有正在运行的任务需要取消（%s）。", arg)
		}
		return true, fmt.Sprintf("已取消 %d 个后台任务。", n)

	case "/model":
		if arg == "" {
			cur := a.store.ModelOverride(chatKey)
			if cur == "" {
				cur = a.cfg.Model.Provider + "/" + a.cfg.Model.Default + " (默认)"
			}
			var avail []string
			for pName, p := range a.cfg.Providers {
				for _, m := range p.Models {
					avail = append(avail, pName+"/"+m)
				}
			}
			return true, fmt.Sprintf("当前模型：%s\n可用：%s\n切换：`/model provider/model` 或 `/model default`", cur, strings.Join(avail, ", "))
		}
		if arg == "default" || arg == "reset" {
			_ = a.store.SetModelOverride(chatKey, "")
			return true, fmt.Sprintf("已恢复默认模型：%s/%s", a.cfg.Model.Provider, a.cfg.Model.Default)
		}
		pName, _, mName, err := a.cfg.ResolveProvider(arg)
		if err != nil {
			return true, fmt.Sprintf("无效模型 %q: %v", arg, err)
		}
		_ = a.store.SetModelOverride(chatKey, pName+"/"+mName)
		return true, fmt.Sprintf("当前会话已切换模型为：%s/%s", pName, mName)

	case "/status":
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		pName, _, mName, _ := a.cfg.ResolveProvider(a.store.ModelOverride(chatKey))
		mcpCount := 0
		if a.mcpMgr != nil {
			for _, st := range a.mcpMgr.Statuses() {
				if st.Connected {
					mcpCount++
				}
			}
		}
		cronCnt := 0
		if a.cronSched != nil {
			cronCnt = a.cronSched.Count()
		}
		sessID := a.store.ActiveSessionID(chatKey)
		history, _ := a.store.Load(sessID)
		estTok := a.estimateContextTokens(chatKey, "status", history)
		return true, fmt.Sprintf(
			"pigo 运行状态\n- 运行时长: %s\n- 内存占用: Alloc=%.1f MB, Sys=%.1f MB\n- 上下文水位: %d / %d tokens\n- 当前模型: %s/%s\n- 后台任务运行中: %d | MCP 已连: %d | Skills: %d | Cron: %d",
			time.Since(a.startedAt).Round(time.Second),
			float64(ms.Alloc)/1024/1024,
			float64(ms.Sys)/1024/1024,
			estTok, a.cfg.Model.ContextLimitTokens,
			pName, mName,
			a.RunningTasksCount(), mcpCount, len(a.currentSkills()), cronCnt,
		)

	case "/skills":
		sks := a.currentSkills()
		if len(sks) == 0 {
			return true, "未发现技能。"
		}
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("已发现 %d 个技能：\n", len(sks)))
		for _, s := range sks {
			sb.WriteString(fmt.Sprintf("- %s: %s\n", s.Name, s.Description))
		}
		return true, strings.TrimSpace(sb.String())

	case "/mcp":
		if a.mcpMgr == nil {
			return true, "MCP 未初始化。"
		}
		sts := a.mcpMgr.Statuses()
		if len(sts) == 0 {
			return true, "未配置 MCP。"
		}
		var sb strings.Builder
		for _, st := range sts {
			state := "disconnected"
			if st.Connected {
				state = fmt.Sprintf("connected (%d tools, %s)", st.ToolCount, st.Mode)
			} else if st.Error != "" {
				state = "error: " + st.Error
			}
			sb.WriteString(fmt.Sprintf("- %s [%s]: %s\n", st.Name, st.Transport, state))
		}
		return true, strings.TrimSpace(sb.String())

	case "/cron":
		if a.cronSched == nil {
			return true, "Cron 调度器未启用。"
		}
		return true, a.cronSched.ListJobs()
	}

	return false, ""
}

// StateSummary holds non-secret runtime state for the desktop/web console.
type StateSummary struct {
	Model              string             `json:"model"`
	GlobalModel        string             `json:"global_model"`
	Models             []string           `json:"models"`
	SessionID          string             `json:"session_id"`
	Messages           []session.Message  `json:"messages"`
	EstimatedTokens    int                `json:"estimated_tokens"`
	ContextLimitTokens int                `json:"context_limit_tokens"`
	CronCount          int                `json:"cron_count"`
	Uptime             string             `json:"uptime"`
	RAMAllocMB         float64            `json:"ram_alloc_mb"`
	RAMSysMB           float64            `json:"ram_sys_mb"`
	MCP                []mcp.ServerStatus `json:"mcp"`
	SkillsCount        int                `json:"skills_count"`
	Tasks              []TaskInfo         `json:"tasks"`
}

func (a *Agent) StateSummary(chatKey string) StateSummary {
	a.mu.RLock()
	globalSpec := a.cfg.Model.Provider + "/" + a.cfg.Model.Default
	override := a.store.ModelOverride(chatKey)
	activeSpec := globalSpec
	if override != "" {
		activeSpec = override
	}
	limitTokens := a.cfg.Model.ContextLimitTokens
	if limitTokens <= 0 {
		limitTokens = 458000
	}
	a.mu.RUnlock()
	avail := a.availableModels()

	sessID := a.store.ActiveSessionID(chatKey)
	tlMsgs, _ := a.store.LoadTimeline(sessID, 120)
	ctxMsgs, _ := a.store.Load(sessID)
	estTok := a.estimateContextTokens(chatKey, "webui", ctxMsgs)

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	var mcpStatuses []mcp.ServerStatus
	if a.mcpMgr != nil {
		mcpStatuses = a.mcpMgr.Statuses()
	}
	cronCnt := 0
	if a.cronSched != nil {
		cronCnt = a.cronSched.Count()
	}

	return StateSummary{
		Model:              activeSpec,
		GlobalModel:        globalSpec,
		Models:             avail,
		SessionID:          sessID,
		Messages:           tlMsgs,
		EstimatedTokens:    estTok,
		ContextLimitTokens: limitTokens,
		CronCount:          cronCnt,
		Uptime:             time.Since(a.startedAt).Round(time.Second).String(),
		RAMAllocMB:         float64(ms.Alloc) / 1024 / 1024,
		RAMSysMB:           float64(ms.Sys) / 1024 / 1024,
		MCP:                mcpStatuses,
		SkillsCount:        len(a.currentSkills()),
		Tasks:              a.ListTasks(),
	}
}

func (a *Agent) MediaRoots() []string {
	a.mu.RLock()
	candidates := []string{
		a.cfg.HomeDir,
		a.cfg.Tools.Cwd,
		a.cfg.SourceDir,
		os.TempDir(),
	}
	a.mu.RUnlock()
	if extra := strings.TrimSpace(os.Getenv("PIGO_MEDIA_ROOTS")); extra != "" {
		for _, part := range filepath.SplitList(extra) {
			candidates = append(candidates, strings.TrimSpace(part))
		}
	}
	seen := make(map[string]bool, len(candidates))
	var out []string
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if abs, err := filepath.Abs(c); err == nil {
			c = abs
		}
		key := strings.ToLower(c)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, c)
	}
	return out
}

func (a *Agent) SetModel(chatKey, modelSpec string, applyGlobal bool) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	pName, _, mName, err := a.cfg.ResolveProvider(modelSpec)
	if err != nil {
		return "", err
	}
	resolved := pName + "/" + mName
	if err := a.store.SetModelOverride(chatKey, resolved); err != nil {
		return "", err
	}
	if applyGlobal {
		a.cfg.Model.Provider = pName
		a.cfg.Model.Default = mName
	}
	return resolved, nil
}

func (a *Agent) NewChat(chatKey string) string {
	lk := a.store.ChatLock(chatKey)
	lk.Lock()
	defer lk.Unlock()
	return a.store.NewSession(chatKey)
}

func (a *Agent) CompactChat(ctx context.Context, chatKey string) (string, error) {
	lk := a.store.ChatLock(chatKey)
	lk.Lock()
	defer lk.Unlock()
	sessID := a.store.ActiveSessionID(chatKey)
	history, err := a.store.Load(sessID)
	if err != nil {
		return "", err
	}
	if len(history) <= 4 {
		return fmt.Sprintf("当前仅 %d 条消息，无需压缩。", len(history)), nil
	}
	compacted, err := a.runCompactionLocked(ctx, chatKey, sessID, history, "控制台手动压缩", a.cfg.Model.KeepRecentMessages)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("已沉淀记忆并压缩：%d → %d 条消息。", len(history), len(compacted)), nil
}

func (a *Agent) recordUsage(channel, provider, model string, u llm.Usage, history []session.Message, reply string) {
	if a.usageLedger == nil {
		return
	}
	promptTok := u.PromptTokens
	compTok := u.CompletionTokens
	if promptTok == 0 && len(history) > 0 {
		promptTok = session.EstimateTokens(history)
	}
	if compTok == 0 && reply != "" {
		compTok = session.EstimateTextTokens(reply)
	}
	total := u.TotalTokens
	if total <= 0 {
		total = promptTok + compTok
	}
	_ = a.usageLedger.Append(usage.Record{
		TS:               time.Now().Format(time.RFC3339),
		Agent:            "PiGo",
		Channel:          channel,
		Provider:         provider,
		Model:            model,
		PromptTokens:     promptTok,
		CacheReadTokens:  u.CacheReadTokens,
		CompletionTokens: compTok,
		TotalTokens:      total,
	})
}

func (a *Agent) availableModels() []string {
	a.mu.RLock()
	if len(a.modelsCache) > 0 && time.Since(a.modelsCacheAt) < 5*time.Minute {
		out := append([]string(nil), a.modelsCache...)
		a.mu.RUnlock()
		return out
	}
	providersCopy := make(map[string]config.Provider, len(a.cfg.Providers))
	for k, v := range a.cfg.Providers {
		providersCopy[k] = v
	}
	a.mu.RUnlock()

	seen := make(map[string]bool)
	var list []string
	add := func(spec string) {
		if spec != "" && !seen[spec] {
			seen[spec] = true
			list = append(list, spec)
		}
	}

	pNames := make([]string, 0, len(providersCopy))
	for k := range providersCopy {
		pNames = append(pNames, k)
	}
	sort.Strings(pNames)

	for _, pName := range pNames {
		p := providersCopy[pName]
		for _, m := range p.Models {
			add(pName + "/" + m)
		}
		if p.BaseURL != "" && p.APIKey != "" {
			cli := llm.NewHTTPClient(p.Proxy, 4*time.Second)
			req, err := http.NewRequest(http.MethodGet, strings.TrimRight(p.BaseURL, "/")+"/models", nil)
			if err == nil {
				req.Header.Set("Authorization", "Bearer "+p.APIKey)
				if resp, err := cli.Do(req); err == nil {
					if resp.StatusCode == 200 {
						var res struct {
							Data []struct {
								ID string `json:"id"`
							} `json:"data"`
						}
						if json.NewDecoder(resp.Body).Decode(&res) == nil {
							for _, d := range res.Data {
								if d.ID != "" {
									add(pName + "/" + d.ID)
								}
							}
						}
					}
					resp.Body.Close()
				}
			}
		}
	}

	a.mu.Lock()
	a.modelsCache = list
	a.modelsCacheAt = time.Now()
	a.mu.Unlock()
	return list
}
