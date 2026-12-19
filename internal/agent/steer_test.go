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

func TestSingleForegroundLiveSteerAndFinalTurnDrain(t *testing.T) {
	var callNum int32
	sawSteer := atomic.Bool{}
	inTurn1 := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	inFinal := make(chan struct{})
	releaseFinal := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&callNum, 1)
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "用 VPS 那个") {
				sawSteer.Store(true)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			close(inTurn1)
			<-releaseTurn1
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":       "tc_1",
							"type":     "function",
							"function": map[string]any{"name": "slow_work", "arguments": `{"ms":20,"label":"first"}`},
						}},
					},
				}},
			})
		case 2:
			// Final-like response arriving while a second steer is injected
			close(inFinal)
			<-releaseFinal
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "准备收尾"},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "已按 VPS 和无限额办好"},
				}},
			})
		}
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

	var r1, r2, r3 string
	var e1, e2, e3 error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r1, e1 = ag.HandleMessage(context.Background(), IncomingMessage{
			Channel: "weixin", ChatID: "u1", Text: "建一个 key",
		})
	}()

	<-inTurn1
	r2, e2 = ag.HandleMessage(context.Background(), IncomingMessage{
		Channel: "weixin", ChatID: "u1", Text: "用 VPS 那个",
	})
	close(releaseTurn1)

	<-inFinal
	r3, e3 = ag.HandleMessage(context.Background(), IncomingMessage{
		Channel: "weixin", ChatID: "u1", Text: "别限额，无限用",
	})
	close(releaseFinal)
	wg.Wait()

	if e1 != nil || e2 != nil || e3 != nil {
		t.Fatalf("unexpected errors: e1=%v e2=%v e3=%v", e1, e2, e3)
	}
	if r2 != "" || r3 != "" {
		t.Fatalf("steer messages must be absorbed into active turn with empty reply, got r2=%q r3=%q", r2, r3)
	}
	if !sawSteer.Load() {
		t.Fatalf("expected active turn to see live steer message")
	}
	if r1 != "已按 VPS 和无限额办好" {
		t.Fatalf("expected final turn to re-run after final-turn steer, got %q", r1)
	}
}

func TestImmediateStopCancelsActiveTurn(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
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
	ag := New(cfg, store, tools.NewRegistry(20000), memory.NewLoader("", nil), nil, nil, nil)

	done := make(chan string, 1)
	go func() {
		res, _ := ag.HandleMessage(context.Background(), IncomingMessage{
			Channel: "weixin", ChatID: "u1", Text: "开始慢操作",
		})
		done <- res
	}()

	<-started
	stopReply, err := ag.HandleMessage(context.Background(), IncomingMessage{
		Channel: "weixin", ChatID: "u1", Text: "停",
	})
	if err != nil || !strings.Contains(stopReply, "已停止") {
		t.Fatalf("stop reply unexpected: err=%v reply=%q", err, stopReply)
	}
	select {
	case res := <-done:
		if !strings.Contains(res, "已停止") {
			t.Fatalf("cancelled turn unexpected reply: %q", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for cancelled turn to exit")
	}
}

func TestBackgroundTaskSteerAndSelfImproveCode(t *testing.T) {
	var sawBGSteer atomic.Bool
	var sawCodingModel atomic.Bool
	var bgStep int32
	inBG := make(chan struct{})
	releaseBG := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Model == "opendesign/claude-sonnet-5.5" {
			sawCodingModel.Store(true)
		}
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "改用无限额") {
				sawBGSteer.Store(true)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		sys := ""
		if len(req.Messages) > 0 {
			sys = req.Messages[0].Content
		}
		if strings.Contains(sys, "后台独立任务") {
			if req.Model == "opendesign/claude-sonnet-5.5" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{
						"finish_reason": "stop",
						"message":       map[string]any{"role": "assistant", "content": "源码改进已完成"},
					}},
				})
				return
			}
			step := atomic.AddInt32(&bgStep, 1)
			if step == 1 {
				close(inBG)
				<-releaseBG
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{
						"finish_reason": "tool_calls",
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []any{map[string]any{
								"id":       "tc_s",
								"type":     "function",
								"function": map[string]any{"name": "slow_work", "arguments": `{"ms":10,"label":"x"}`},
							}},
						},
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "后台已按纠偏完成"},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "ok"},
			}},
		})
	}))
	defer srv.Close()

	home := t.TempDir()
	cfg := config.DefaultConfig(home)
	cfg.Model.Provider = "magpie"
	cfg.Model.Default = "auto/deepseek-v4.1-flash"
	cfg.Providers = map[string]config.Provider{
		"magpie": {
			BaseURL: srv.URL,
			Models:  []string{"auto/deepseek-v4.1-flash", "opendesign/claude-sonnet-5.5"},
			Proxy:   "direct",
		},
	}
	store, _ := session.NewStore(home)
	reg := tools.NewRegistry(20000)
	reg.Register(&sleepTool{})
	ag := New(cfg, store, reg, memory.NewLoader("", nil), nil, nil, nil)
	del := &mockDelivery{ch: make(chan deliveredMsg, 4)}
	ag.SetDeliveryRouter(del)

	// 1. task_steer
	info, err := ag.taskMgr.Start(ag, StartTaskRequest{
		Title: "建key", Goal: "给熊二建key", OriginChannel: "weixin", OriginChatID: "u1", OriginChatKey: "main",
	})
	if err != nil {
		t.Fatalf("Start task: %v", err)
	}
	<-inBG
	if err := ag.taskMgr.Steer(info.ID, "改用无限额"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	close(releaseBG)
	select {
	case m := <-del.ch:
		if !strings.Contains(m.text, "后台已按纠偏完成") {
			t.Fatalf("unexpected delivery: %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for steered background task")
	}
	if !sawBGSteer.Load() {
		t.Fatalf("background task did not receive steer instruction")
	}

	// 2. self_improve_code picks strong coding model
	out, err := reg.Execute(context.Background(), "self_improve_code", `{"goal":"优化日志格式"}`)
	if err != nil || !strings.Contains(out, "claude-sonnet-5.5") {
		t.Fatalf("self_improve_code failed: err=%v out=%s", err, out)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !sawCodingModel.Load() {
		time.Sleep(15 * time.Millisecond)
	}
	if !sawCodingModel.Load() {
		t.Fatalf("expected self_improve_code to call opendesign/claude-sonnet-5.5")
	}
}

func TestContextHygieneAndSendMediaCompaction(t *testing.T) {
	// 1. Trim oversized non-send_media tool outputs, preserve send_media
	big := strings.Repeat("中", 2000) // 6000 bytes
	produced := []session.Message{
		{Role: "tool", Name: "run_command", Content: big},
		{Role: "tool", Name: "send_media", Content: "Sent C:\\tmp\\final.txt to WeChat"},
	}
	san := sanitizeProducedForContext(produced)
	if len(san[0].Content) >= 3000 || !strings.Contains(san[0].Content, "[trimmed for context hygiene]") {
		t.Fatalf("expected run_command output trimmed safely, got len=%d", len(san[0].Content))
	}
	if san[1].Content != produced[1].Content {
		t.Fatalf("send_media result must be preserved verbatim")
	}

	// 2. Verify summarizeHistory includes send_media tool outputs
	var sawSendMedia atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "tool(send_media):") && strings.Contains(string(body), "final.txt") {
			sawSendMedia.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "摘要OK"},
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
	ag := New(cfg, store, tools.NewRegistry(20000), memory.NewLoader("", nil), nil, nil, nil)
	_, err := ag.summarizeHistory(context.Background(), "main", []session.Message{
		{Role: "user", Content: "把文件发我"},
		{Role: "tool", Name: "send_media", Content: "Sent C:\\tmp\\final.txt to WeChat"},
		{Role: "assistant", Content: "已发"},
	})
	if err != nil {
		t.Fatalf("summarizeHistory: %v", err)
	}
	if !sawSendMedia.Load() {
		t.Fatalf("expected summarizeHistory to include tool(send_media)")
	}
}
