package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/millerled/pigo/internal/config"
	"github.com/millerled/pigo/internal/memory"
	"github.com/millerled/pigo/internal/session"
	"github.com/millerled/pigo/internal/tools"
)

type mockDelivery struct {
	mu   sync.Mutex
	msgs []deliveredMsg
	ch   chan deliveredMsg
}

type deliveredMsg struct {
	channel string
	chatID  string
	text    string
}

func (d *mockDelivery) SendText(ctx context.Context, channel, chatID, text string) error {
	m := deliveredMsg{channel: channel, chatID: chatID, text: text}
	d.mu.Lock()
	d.msgs = append(d.msgs, m)
	d.mu.Unlock()
	select {
	case d.ch <- m:
	default:
	}
	return nil
}

type sleepTool struct {
	seenTaskStart atomic.Bool
}

func (s *sleepTool) Name() string        { return "slow_work" }
func (s *sleepTool) Description() string { return "Simulate slow work" }
func (s *sleepTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ms":    map[string]any{"type": "integer"},
			"label": map[string]any{"type": "string"},
		},
	}
}
func (s *sleepTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Ms    int    `json:"ms"`
		Label string `json:"label"`
	}
	_ = json.Unmarshal(raw, &args)
	if args.Ms <= 0 {
		args.Ms = 50
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(time.Duration(args.Ms) * time.Millisecond):
		return "done:" + args.Label, nil
	}
}

func TestBackgroundTasksParallelWithForeground(t *testing.T) {
	var sawLiveTaskInFG atomic.Bool
	var bgSawTaskStart atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")

		sys := ""
		if len(req.Messages) > 0 {
			sys = req.Messages[0].Content
		}
		lastUser := ""
		hasToolResult := false
		for _, m := range req.Messages {
			if m.Role == "user" {
				lastUser = m.Content
			}
			if m.Role == "tool" {
				hasToolResult = true
			}
		}

		if strings.Contains(sys, "后台独立任务") {
			for _, tl := range req.Tools {
				if tl.Function.Name == "task_start" {
					bgSawTaskStart.Store(true)
				}
			}
			if !hasToolResult {
				arg := `{"ms":250,"label":"A"}`
				if strings.Contains(lastUser, "任务B") {
					arg = `{"ms":220,"label":"B"}`
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{
						"finish_reason": "tool_calls",
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []any{map[string]any{
								"id":       "tc_slow",
								"type":     "function",
								"function": map[string]any{"name": "slow_work", "arguments": arg},
							}},
						},
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "后台完成报告: " + lastUser},
				}},
			})
			return
		}

		// Foreground
		if strings.Contains(lastUser, "快速问题") {
			if strings.Contains(sys, "<live_parallel_state>") && strings.Contains(sys, "正在后台运行的任务") {
				sawLiveTaskInFG.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "前台秒回42"},
				}},
			})
			return
		}

		if !hasToolResult && strings.Contains(lastUser, "启动两个") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{
							map[string]any{
								"id":       "tc_1",
								"type":     "function",
								"function": map[string]any{"name": "task_start", "arguments": `{"title":"任务A","goal":"执行任务A"}`},
							},
							map[string]any{
								"id":       "tc_2",
								"type":     "function",
								"function": map[string]any{"name": "task_start", "arguments": `{"title":"任务B","goal":"执行任务B"}`},
							},
						},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "已派发两个后台任务"},
			}},
		})
	}))
	defer srv.Close()

	home := t.TempDir()
	cfg := config.DefaultConfig(home)
	cfg.Model.Provider = "mock"
	cfg.Model.Default = "mock-model"
	cfg.Providers = map[string]config.Provider{
		"mock": {BaseURL: srv.URL, Models: []string{"mock-model"}, Proxy: "direct"},
	}
	store, err := session.NewStore(home)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	reg := tools.NewRegistry(20000)
	reg.Register(&sleepTool{})

	ag := New(cfg, store, reg, memory.NewLoader("", nil), nil, nil, nil)
	del := &mockDelivery{ch: make(chan deliveredMsg, 8)}
	ag.SetDeliveryRouter(del)

	ctx := context.Background()
	reply, err := ag.HandleMessage(ctx, IncomingMessage{
		Channel: "weixin", ChatID: "user1", Text: "启动两个后台任务",
	})
	if err != nil || !strings.Contains(reply, "已派发") {
		t.Fatalf("dispatch failed: err=%v reply=%s", err, reply)
	}

	// Foreground question must return immediately while background tasks are still running
	startFG := time.Now()
	fgReply, err := ag.HandleMessage(ctx, IncomingMessage{
		Channel: "weixin", ChatID: "user1", Text: "快速问题：1+1=?",
	})
	if err != nil || fgReply != "前台秒回42" {
		t.Fatalf("foreground failed: err=%v reply=%s", err, fgReply)
	}
	if time.Since(startFG) > 200*time.Millisecond {
		t.Fatalf("foreground blocked too long: %v", time.Since(startFG))
	}
	if !sawLiveTaskInFG.Load() {
		t.Fatalf("expected foreground system prompt to include <live_parallel_state>")
	}

	// Wait for both background deliveries
	for i := 0; i < 2; i++ {
		select {
		case m := <-del.ch:
			if m.channel != "weixin" || m.chatID != "user1" || !strings.Contains(m.text, "✅ 【后台完成") {
				t.Fatalf("unexpected delivery: %+v", m)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for background task delivery %d", i+1)
		}
	}

	if bgSawTaskStart.Load() {
		t.Fatalf("background task must NOT see task_start tool")
	}

	// Verify main context has clean user->assistant pairs from task receipts
	sessID := store.ActiveSessionID("main")
	msgs, err := store.Load(sessID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	receipts := 0
	for _, m := range msgs {
		if m.Channel == "task" && m.Role == "user" && strings.Contains(m.Content, "[系统回执") {
			receipts++
		}
	}
	if receipts != 2 {
		t.Fatalf("expected 2 task receipts in main context, got %d", receipts)
	}
}

func TestConcurrentForegroundTurnsNoCrossTalk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		lastUser := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				lastUser = m.Content
			}
		}
		if strings.Contains(lastUser, "慢问题") {
			time.Sleep(120 * time.Millisecond)
		} else {
			time.Sleep(10 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "ANS:" + lastUser},
			}},
		})
	}))
	defer srv.Close()

	home := t.TempDir()
	cfg := config.DefaultConfig(home)
	cfg.Model.Provider = "mock"
	cfg.Model.Default = "mock-model"
	cfg.Providers = map[string]config.Provider{
		"mock": {BaseURL: srv.URL, Models: []string{"mock-model"}, Proxy: "direct"},
	}
	store, err := session.NewStore(home)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ag := New(cfg, store, tools.NewRegistry(20000), memory.NewLoader("", nil), nil, nil, nil)

	// Cross-channel concurrent turns serialize cleanly on the single foreground brain.
	var wg sync.WaitGroup
	var r1, r2 string
	var e1, e2 error
	wg.Add(2)
	go func() {
		defer wg.Done()
		r1, e1 = ag.HandleMessage(context.Background(), IncomingMessage{
			Channel: "weixin", ChatID: "u1", Text: "慢问题请查一下",
		})
	}()
	time.Sleep(15 * time.Millisecond)
	go func() {
		defer wg.Done()
		r2, e2 = ag.HandleMessage(context.Background(), IncomingMessage{
			Channel: "feishu", ChatID: "c1", Text: "快问题现在几点",
		})
	}()
	wg.Wait()

	if e1 != nil || e2 != nil {
		t.Fatalf("errors: e1=%v e2=%v", e1, e2)
	}
	if !strings.Contains(r1, "ANS:慢问题请查一下") || !strings.Contains(r2, "ANS:快问题现在几点") {
		t.Fatalf("unexpected replies: r1=%q r2=%q", r1, r2)
	}

	// Context JSONL must have contiguous user->assistant pairs (zero interleaving)
	msgs, err := store.Load(store.ActiveSessionID("main"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("expected 4 messages in context, got %d", len(msgs))
	}
	if msgs[0].Role != "user" || msgs[1].Role != "assistant" || msgs[2].Role != "user" || msgs[3].Role != "assistant" {
		t.Fatalf("unexpected role sequence: %s, %s, %s, %s", msgs[0].Role, msgs[1].Role, msgs[2].Role, msgs[3].Role)
	}
}

func TestTaskCancelSlashAndTool(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		hasTool := false
		for _, m := range req.Messages {
			if m.Role == "tool" {
				hasTool = true
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "后台独立任务") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":       "tc_wait",
							"type":     "function",
							"function": map[string]any{"name": "slow_work", "arguments": `{"ms":5000,"label":"wait"}`},
						}},
					},
				}},
			})
			return
		}
		if !hasTool {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":       "tc_start",
							"type":     "function",
							"function": map[string]any{"name": "task_start", "arguments": `{"title":"长任务","goal":"等待5秒"}`},
						}},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "已启动"},
			}},
		})
	}))
	defer srv.Close()

	home := t.TempDir()
	cfg := config.DefaultConfig(home)
	cfg.Model.Provider = "mock"
	cfg.Model.Default = "mock-model"
	cfg.Providers = map[string]config.Provider{
		"mock": {BaseURL: srv.URL, Models: []string{"mock-model"}, Proxy: "direct"},
	}
	store, _ := session.NewStore(home)
	reg := tools.NewRegistry(20000)
	reg.Register(&sleepTool{})
	ag := New(cfg, store, reg, memory.NewLoader("", nil), nil, nil, nil)

	if _, err := ag.HandleMessage(context.Background(), IncomingMessage{Channel: "webui", ChatID: "desktop", Text: "跑个长任务"}); err != nil {
		t.Fatalf("start task: %v", err)
	}
	tasksOut, _ := ag.HandleMessage(context.Background(), IncomingMessage{Channel: "webui", ChatID: "desktop", Text: "/tasks"})
	if !strings.Contains(tasksOut, "#t-1") || !strings.Contains(tasksOut, "running") {
		t.Fatalf("unexpected /tasks output: %s", tasksOut)
	}
	cancelOut, _ := ag.HandleMessage(context.Background(), IncomingMessage{Channel: "webui", ChatID: "desktop", Text: "/cancel t-1"})
	if !strings.Contains(cancelOut, "已取消 1 个后台任务") {
		t.Fatalf("unexpected /cancel output: %s", cancelOut)
	}
	info, ok := ag.taskMgr.Get("t-1")
	if !ok || info.Status != "cancelled" {
		t.Fatalf("expected t-1 cancelled, got %+v (ok=%v)", info, ok)
	}
}
