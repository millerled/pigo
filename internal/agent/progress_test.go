package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/millerled/pigo/internal/config"
	"github.com/millerled/pigo/internal/memory"
	"github.com/millerled/pigo/internal/session"
	"github.com/millerled/pigo/internal/tools"
)

func TestFormatToolProgressAndPrivacy(t *testing.T) {
	calls := []session.ToolCall{
		{Function: session.FunctionCall{Name: "read_file", Arguments: `{"path":"D:\\workspace\\pigo\\internal\\agent\\agent.go"}`}},
		{Function: session.FunctionCall{Name: "run_command", Arguments: `{"command":"echo Bearer sk-secret1234567890abcd"}`}},
		{Function: session.FunctionCall{Name: "web_search", Arguments: `{"query":"golang sse"}`}},
	}
	got := formatToolProgress(calls)
	if !strings.Contains(got, "读取文件(agent.go)") {
		t.Fatalf("expected filename hint in progress, got %q", got)
	}
	if !strings.Contains(got, "执行命令") || strings.Contains(got, "secret1234567890") || strings.Contains(got, "echo") {
		t.Fatalf("run_command must never leak command args, got %q", got)
	}
	if !strings.Contains(got, "联网搜索(golang sse)") {
		t.Fatalf("expected web_search hint, got %q", got)
	}
}

func TestBuildTurnProgressEventsDropsReasoning(t *testing.T) {
	calls := []session.ToolCall{
		{Function: session.FunctionCall{Name: "update_plan", Arguments: `{"steps":[{"title":"Step1","status":"done"}]}`}},
		{Function: session.FunctionCall{Name: "read_file", Arguments: `{"path":"note.txt"}`}},
	}
	// When update_plan is in the same batch, no duplicate commentary event is emitted
	evs := buildTurnProgressEvents(1, "已定位配置文件，接下来读取 note.txt 检查 key sk-abc1234567890xyz", calls)
	if len(evs) != 1 || evs[0].Kind != "tool" || strings.Contains(evs[0].ToolLine, "update_plan") || !strings.Contains(evs[0].ToolLine, "读取文件(note.txt)") {
		t.Fatalf("expected single tool event when update_plan is in same batch, got %+v", evs)
	}

	// Without update_plan, commentary is emitted with secret redaction
	evs2 := buildTurnProgressEvents(1, "已定位配置文件，接下来读取 note.txt 检查 key sk-abc1234567890xyz", calls[1:])
	if len(evs2) != 2 || evs2[0].Kind != "commentary" || strings.Contains(evs2[0].Commentary, "sk-abc1234567890xyz") || !strings.Contains(evs2[0].Commentary, "<redacted:sk-...>") {
		t.Fatalf("unexpected commentary event: %+v", evs2)
	}

	// Final non-tool turn must emit zero events (never dump reasoning)
	if finalEvs := buildTurnProgressEvents(2, "最终回答", nil); len(finalEvs) != 0 {
		t.Fatalf("expected 0 events on non-tool turn, got %+v", finalEvs)
	}
}

func TestFormatPlanTextIcons(t *testing.T) {
	txt := FormatPlanText(session.PlanState{
		Title: "排查网关启动",
		Steps: []session.PlanStep{
			{Title: "检查进程", Status: "done"},
			{Title: "读取日志", Status: "in_progress"},
			{Title: "验证接口", Status: "pending"},
			{Title: "旧步跳过", Status: "skipped"},
			{Title: "异常项", Status: "failed"},
		},
		Note: "已确认进程在跑，正在查看日志报错。",
	})
	for _, want := range []string{"📋 排查网关启动 (1/5)", "☑️ 检查进程", "🔄 读取日志", "⬜ 验证接口", "⏭️ 旧步跳过", "❌ 异常项", "👉 已确认进程在跑，正在查看日志报错。"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("FormatPlanText missing %q in:\n%s", want, txt)
		}
	}
}

func TestFormatPlanCompact(t *testing.T) {
	plan := session.PlanState{
		Title: "排查网关启动",
		Steps: []session.PlanStep{
			{Title: "检查进程", Status: "done"},
			{Title: "读取日志文件", Status: "in_progress"},
			{Title: "验证接口", Status: "pending"},
		},
	}
	got := FormatPlanCompact(plan)
	if got != "📋 计划 1/3 · 正在「读取日志文件」" {
		t.Fatalf("unexpected compact plan: %q", got)
	}
	if strings.Contains(got, "\n") {
		t.Fatalf("compact plan must be one line: %q", got)
	}

	// Falls back to the first pending step when nothing is in progress.
	got = FormatPlanCompact(session.PlanState{Steps: []session.PlanStep{
		{Title: "甲", Status: "done"},
		{Title: "乙", Status: "pending"},
	}})
	if got != "📋 计划 1/2 · 正在「乙」" {
		t.Fatalf("unexpected pending fallback: %q", got)
	}

	// Empty plan renders nothing.
	if s := FormatPlanCompact(session.PlanState{}); s != "" {
		t.Fatalf("expected empty string for empty plan, got %q", s)
	}
}

func TestUpdatePlanAndCommentaryTimelinePersistence(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	_ = os.WriteFile(filepath.Join(work, "note.txt"), []byte("hello-world"), 0o644)

	var turn int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&turn, 1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role":              "assistant",
						"content":           "先拆解任务并读取 note.txt 核对内容。",
						"reasoning_content": "RAW_CHAIN_OF_THOUGHT_MUST_NOT_LEAK",
						"tool_calls": []any{
							map[string]any{
								"id":   "call_plan_1",
								"type": "function",
								"function": map[string]any{
									"name":      "update_plan",
									"arguments": `{"title":"读取并校验","steps":[{"title":"读取 note.txt","status":"in_progress"},{"title":"输出核对结果","status":"pending"}],"note":"正在读取 note.txt"}`,
								},
							},
							map[string]any{
								"id":   "call_read",
								"type": "function",
								"function": map[string]any{
									"name":      "read_file",
									"arguments": `{"path":"note.txt"}`,
								},
							},
						},
					},
				}},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role":              "assistant",
						"reasoning_content": "RAW_CHAIN_OF_THOUGHT_2",
						"tool_calls": []any{
							map[string]any{
								"id":   "call_plan_2",
								"type": "function",
								"function": map[string]any{
									"name":      "update_plan",
									"arguments": `{"title":"读取并校验","steps":[{"title":"读取 note.txt","status":"done"},{"title":"输出核对结果","status":"done"}],"note":"已读到内容，准备回复"}`,
								},
							},
						},
					},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "stop",
					"message": map[string]any{
						"role":              "assistant",
						"content":           "文件内容是 hello-world",
						"reasoning_content": "FINAL_RAW_REASONING_MUST_NOT_LEAK",
					},
				}},
			})
		}
	}))
	defer srv.Close()

	cfg := config.DefaultConfig(home)
	cfg.Model.Provider = "mock"
	cfg.Model.Default = "mock-model"
	cfg.Providers = map[string]config.Provider{
		"mock": {BaseURL: srv.URL, Models: []string{"mock-model"}, Proxy: "direct"},
	}
	cfg.Tools.Cwd = work

	store, err := session.NewStore(home)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	reg := tools.NewRegistry(20000)
	reg.Register(&tools.ReadFileTool{Cwd: work})
	ag := New(cfg, store, reg, memory.NewLoader("", nil), nil, nil, nil)

	var events []ProgressEvent
	reply, err := ag.HandleMessage(context.Background(), IncomingMessage{
		Channel: "webui",
		ChatID:  "desktop",
		Text:    "按步骤读一下 note.txt",
		OnProgressEvent: func(ev ProgressEvent) {
			events = append(events, ev)
		},
	})
	if err != nil || reply != "文件内容是 hello-world" {
		t.Fatalf("HandleMessage failed: err=%v reply=%s", err, reply)
	}

	sawPlan := false
	for _, ev := range events {
		if strings.Contains(ev.Formatted, "RAW_CHAIN_OF_THOUGHT") || strings.Contains(ev.Formatted, "FINAL_RAW_REASONING") {
			t.Fatalf("raw reasoning leaked into progress event: %+v", ev)
		}
		if ev.Kind == "plan" {
			sawPlan = true
		}
		if ev.Kind == "commentary" {
			t.Fatalf("expected no duplicate commentary event when update_plan is in same batch, got %+v", ev)
		}
	}
	if !sawPlan {
		t.Fatalf("expected plan events, got %+v", events)
	}

	sessID := store.ActiveSessionID("main")
	tl, err := store.LoadTimeline(sessID, 10)
	if err != nil || len(tl) < 2 {
		t.Fatalf("LoadTimeline failed: err=%v len=%d", err, len(tl))
	}
	last := tl[len(tl)-1]
	if last.Plan == nil || len(last.Plan.Steps) != 2 || last.Plan.Steps[0].Status != "done" || last.Plan.Steps[1].Status != "done" {
		t.Fatalf("expected completed Plan on timeline, got %+v", last.Plan)
	}
	if len(last.Updates) == 0 {
		t.Fatalf("expected Updates on timeline, got empty")
	}

	ctxMsgs, err := store.Load(sessID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, m := range ctxMsgs {
		if m.Plan != nil || len(m.Updates) > 0 {
			t.Fatalf("session.jsonl context must not store Plan/Updates, got %+v", m)
		}
	}
}

func TestAntiBruteForceNudgeAndWeixinAutoComplete(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	_ = os.WriteFile(filepath.Join(work, "a.txt"), []byte("alpha"), 0o644)

	var turn int32
	var sawPlanGateNudge atomic.Bool
	var sawPhaseNudge atomic.Bool
	var sawExecProtoAtEnd atomic.Bool
	var sawNudgeOnTurn2 atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&turn, 1)
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		if len(req.Messages) > 0 {
			sys := strings.TrimSpace(req.Messages[0].Content)
			protoIdx := strings.Index(sys, "</execution_protocol>")
			timeIdx := strings.Index(sys, "当前时间:")
			if protoIdx > 0 && timeIdx > protoIdx {
				sawExecProtoAtEnd.Store(true)
			}
		}
		for _, m := range req.Messages {
			if m.Role == "tool" {
				if strings.Contains(m.Content, "[提示 · 按需拆解]") {
					if n == 3 {
						sawNudgeOnTurn2.Store(true)
					}
					sawPlanGateNudge.Store(true)
				}
				if strings.Contains(m.Content, "[提示 · 同步进度]") {
					sawPhaseNudge.Store(true)
				}
			}
		}

		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1, 2, 3:
			// 3 tool turns without calling update_plan -> soft nudge fires after turn 3 (visible on turn 4)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":       "tc_r",
							"type":     "function",
							"function": map[string]any{"name": "read_file", "arguments": `{"path":"a.txt"}`},
						}},
					},
				}},
			})
		case 4:
			// After turn-3 nudge, call update_plan with interim content fallback note
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role":    "assistant",
						"content": "已补建任务清单，接下来核对最后一步。",
						"tool_calls": []any{map[string]any{
							"id":   "tc_plan",
							"type": "function",
							"function": map[string]any{
								"name":      "update_plan",
								"arguments": `{"title":"核对文件","steps":[{"title":"读取 a.txt","status":"done"},{"title":"整理结论","status":"in_progress"}]}`,
							},
						}},
					},
				}},
			})
		case 5, 6, 7:
			// 3 more silent tool turns after update_plan -> triggers soft phase update reminder (visible on turn 8)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":       "tc_r2",
							"type":     "function",
							"function": map[string]any{"name": "read_file", "arguments": `{"path":"a.txt"}`},
						}},
					},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "核对完成：alpha"},
				}},
			})
		}
	}))
	defer srv.Close()

	cfg := config.DefaultConfig(home)
	cfg.Model.Provider = "mock"
	cfg.Model.Default = "mock-model"
	cfg.Providers = map[string]config.Provider{
		"mock": {BaseURL: srv.URL, Models: []string{"mock-model"}, Proxy: "direct"},
	}
	cfg.Tools.Cwd = work

	store, _ := session.NewStore(home)
	reg := tools.NewRegistry(20000)
	reg.Register(&tools.ReadFileTool{Cwd: work})
	ag := New(cfg, store, reg, memory.NewLoader("", nil), nil, nil, nil)

	var evKinds []string
	var fallbackNote string
	reply, err := ag.HandleMessage(context.Background(), IncomingMessage{
		Channel: "weixin",
		ChatID:  "u1",
		Text:    "帮我多步检查 a.txt",
		OnProgressEvent: func(ev ProgressEvent) {
			evKinds = append(evKinds, ev.Kind)
			if ev.Kind == "plan" && ev.Plan != nil {
				fallbackNote = ev.Plan.Note
			}
		},
	})
	if err != nil {
		t.Fatalf("HandleMessage failed: %v", err)
	}
	if !sawExecProtoAtEnd.Load() {
		t.Fatalf("expected <execution_protocol> near end of system prompt before trailing dynamic timestamp")
	}
	if sawNudgeOnTurn2.Load() {
		t.Fatalf("2-turn lookup must NOT trigger plan nudge early")
	}
	if !sawPlanGateNudge.Load() {
		t.Fatalf("expected soft plan nudge after turn 3")
	}
	if !sawPhaseNudge.Load() {
		t.Fatalf("expected soft phase update reminder after 3 tool turns")
	}
	if fallbackNote != "已补建任务清单，接下来核对最后一步。" {
		t.Fatalf("expected interimContent fallback Note in plan, got %q", fallbackNote)
	}
	for _, k := range evKinds {
		if k == "commentary" {
			t.Fatalf("expected no duplicate commentary event when update_plan is in same turn, got %v", evKinds)
		}
	}
	// WeChat final reply should auto-complete remaining in_progress step and include 📋 (2/2)
	if !strings.Contains(reply, "📋 核对文件 (2/2)") || !strings.Contains(reply, "☑️ 整理结论") || !strings.Contains(reply, "核对完成：alpha") {
		t.Fatalf("unexpected WeChat reply with auto-completed plan:\n%s", reply)
	}
	// Verify nudges were NOT saved into session.jsonl
	ctxMsgs, _ := store.Load(store.ActiveSessionID("main"))
	for _, m := range ctxMsgs {
		if strings.Contains(m.Content, "[提示 ·") {
			t.Fatalf("nudge must not be persisted to session.jsonl, got %q", m.Content)
		}
	}
}

func TestBuildWireContentMultimodal(t *testing.T) {
	imgPath := filepath.Join(t.TempDir(), "shot.png")
	_ = os.WriteFile(imgPath, []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, 0o644)

	m := session.Message{
		Role:       "user",
		Content:    "看这张报错截图",
		ImagePaths: []string{imgPath},
	}

	plain := buildWireContent(m, false)
	if s, ok := plain.(string); !ok || s != m.Content {
		t.Fatalf("expected plain string when includeImages=false, got %T %v", plain, plain)
	}

	mm := buildWireContent(m, true)
	parts, ok := mm.([]map[string]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("expected 2 multimodal parts, got %T %v", mm, mm)
	}
	if parts[0]["type"] != "text" || parts[1]["type"] != "image_url" {
		t.Fatalf("unexpected multimodal part types: %+v", parts)
	}
	imgObj := parts[1]["image_url"].(map[string]any)
	if !strings.HasPrefix(imgObj["url"].(string), "data:image/png;base64,") {
		t.Fatalf("unexpected image data url: %v", imgObj["url"])
	}
}
