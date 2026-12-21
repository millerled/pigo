package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/millerled/pigo/internal/config"
	"github.com/millerled/pigo/internal/memory"
	"github.com/millerled/pigo/internal/session"
	"github.com/millerled/pigo/internal/tools"
)

func TestInspectImageTool(t *testing.T) {
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	imgPath := filepath.Join(t.TempDir(), "dot.png")
	if err := os.WriteFile(imgPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	var sawImageURL atomic.Bool
	var toolsOmitted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		if toolsField, ok := req["tools"]; !ok || toolsField == nil {
			toolsOmitted.Store(true)
		}
		if strings.Contains(string(body), "image_url") && strings.Contains(string(body), "data:image/png;base64,") {
			sawImageURL.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "识别结果：一张 1x1 像素测试图"},
			}},
		})
	}))
	defer srv.Close()

	home := t.TempDir()
	cfg := config.DefaultConfig(home)
	cfg.Model.Provider = "mock"
	cfg.Model.Default = "mock-vision"
	cfg.Providers = map[string]config.Provider{
		"mock": {BaseURL: srv.URL, Models: []string{"mock-vision"}, Proxy: "direct"},
	}
	store, _ := session.NewStore(home)
	reg := tools.NewRegistry(20000)
	_ = New(cfg, store, reg, memory.NewLoader("", nil), nil, nil, nil)

	args, _ := json.Marshal(map[string]any{"path": imgPath, "prompt": "这是什么图"})
	out, err := reg.Execute(context.Background(), "inspect_image", string(args))
	if err != nil {
		t.Fatalf("inspect_image failed: %v", err)
	}
	if !sawImageURL.Load() {
		t.Fatalf("expected multimodal image_url payload in request")
	}
	if !toolsOmitted.Load() {
		t.Fatalf("expected tools omitted in vision call")
	}
	if !strings.Contains(out, "1x1 像素测试图") {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestMidTurnImageSteerAndChatIsolation(t *testing.T) {
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	imgPath := filepath.Join(t.TempDir(), "followup.png")
	_ = os.WriteFile(imgPath, pngBytes, 0o644)

	started := make(chan struct{})
	release := make(chan struct{})
	var callNum int32
	var sawSteeredImg atomic.Bool
	var sawCrossChat atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&callNum, 1)
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		if n <= 2 && strings.Contains(s, "CHAT_B_SECRET") {
			sawCrossChat.Store(true)
		}
		if n == 2 && strings.Contains(s, "data:image/png;base64,") && strings.Contains(s, "补充这张图") {
			sawSteeredImg.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			close(started)
			<-release
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "准备收尾"},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "已看到补充图片"},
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

	doneA := make(chan string, 1)
	go func() {
		rep, _ := ag.HandleMessage(context.Background(), IncomingMessage{
			Channel: "feishu", ChatID: "chatA", UserID: "u1", Text: "帮我看看",
		})
		doneA <- rep
	}()

	<-started
	// Same chat sends a follow-up image while turn A is active -> must steer with image.
	repSteer, err := ag.HandleMessage(context.Background(), IncomingMessage{
		Channel: "feishu", ChatID: "chatA", UserID: "u1", Text: "补充这张图", ImagePaths: []string{imgPath},
	})
	if err != nil || repSteer != "" {
		t.Fatalf("expected same-chat steer accepted (empty reply), got err=%v rep=%q", err, repSteer)
	}

	// Different chat B sends a message while chat A is active -> must queue, NOT steer A.
	doneB := make(chan string, 1)
	go func() {
		rep, _ := ag.HandleMessage(context.Background(), IncomingMessage{
			Channel: "feishu", ChatID: "chatB", UserID: "u1", Text: "CHAT_B_SECRET",
		})
		doneB <- rep
	}()
	time.Sleep(40 * time.Millisecond)
	close(release)

	repA := <-doneA
	if repA != "已看到补充图片" {
		t.Fatalf("expected A to finish after steered image, got %q", repA)
	}
	<-doneB
	if !sawSteeredImg.Load() {
		t.Fatalf("expected steered image_url to reach LLM on call 2")
	}
	if sawCrossChat.Load() {
		t.Fatalf("chat B message leaked into chat A active turn")
	}
}

type failingDeliveryRouter struct{}

func (failingDeliveryRouter) SendText(context.Context, string, string, string) error {
	return errors.New("network down")
}

func TestBackgroundTaskPreservesReplyTargetMaxTurnsAndDeliveryFailure(t *testing.T) {
	home := t.TempDir()
	cfg := config.DefaultConfig(home)
	cfg.Model.Provider = "mock"
	cfg.Model.Default = "mock-model"
	var count int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&count, 1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":   "c1",
							"type": "function",
							"function": map[string]any{
								"name":      "check_target",
								"arguments": `{}`,
							},
						}},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "达上限汇总"},
			}},
		})
	}))
	defer srv.Close()

	cfg.Providers = map[string]config.Provider{
		"mock": {BaseURL: srv.URL, Models: []string{"mock-model"}, Proxy: "direct"},
	}
	store, _ := session.NewStore(home)
	reg := tools.NewRegistry(20000)
	var seenTarget tools.ReplyTarget
	reg.Register(&funcTool{
		name: "check_target",
		fn: func(ctx context.Context, _ json.RawMessage) (string, error) {
			seenTarget = tools.ReplyTargetFromContext(ctx)
			return "ok", nil
		},
	})
	ag := New(cfg, store, reg, memory.NewLoader("", nil), nil, nil, nil)
	ag.SetDeliveryRouter(failingDeliveryRouter{})

	info, err := ag.taskMgr.Start(ag, StartTaskRequest{
		Title:         "测试目标与上限",
		Goal:          "检查目标",
		MaxTurns:      1,
		OriginChannel: "weixin",
		OriginChatID:  "wx_user_1",
		OriginChatKey: "main",
	})
	if err != nil {
		t.Fatalf("Start task failed: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var final TaskInfo
	for time.Now().Before(deadline) {
		got, ok := ag.taskMgr.Get(info.ID)
		if ok && got.Status != "running" {
			final = got
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if seenTarget.Channel != "weixin" || seenTarget.ChatID != "wx_user_1" {
		t.Fatalf("expected ReplyTarget preserved as weixin/wx_user_1, got %+v", seenTarget)
	}
	if final.Status != "max_turns" {
		t.Fatalf("expected status=max_turns, got %q", final.Status)
	}

	// Wait briefly for onBackgroundTaskFinished to append receipt.
	time.Sleep(60 * time.Millisecond)
	msgs, _ := store.Load(store.ActiveSessionID("main"))
	joined := ""
	for _, m := range msgs {
		joined += m.Content + "\n"
	}
	if strings.Contains(joined, "已同步给用户") || strings.Contains(joined, "已完成并推送") {
		t.Fatalf("must not claim delivered when SendText failed, got:\n%s", joined)
	}
	if !strings.Contains(joined, "失败") {
		t.Fatalf("expected delivery failure noted in session context, got:\n%s", joined)
	}
}

func TestCompactionRejectsEmptySummary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "length",
				"message":       map[string]any{"role": "assistant", "content": "   "},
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

	sessID := store.ActiveSessionID("main")
	hist := []session.Message{
		{Role: "user", Content: "m1"},
		{Role: "assistant", Content: "a1"},
		{Role: "user", Content: "m2"},
		{Role: "assistant", Content: "a2"},
	}
	_ = store.AppendContextOnly(sessID, hist...)
	_, err := ag.runCompactionLocked(context.Background(), "main", sessID, hist, "test", 1)
	if err == nil {
		t.Fatalf("expected error on empty compaction summary")
	}
	after, _ := store.Load(sessID)
	if len(after) != len(hist) {
		t.Fatalf("original history must be preserved on empty summary, got %d want %d", len(after), len(hist))
	}
}

type funcTool struct {
	name string
	fn   func(context.Context, json.RawMessage) (string, error)
}

func (f *funcTool) Name() string               { return f.name }
func (f *funcTool) Description() string        { return f.name }
func (f *funcTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (f *funcTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	return f.fn(ctx, raw)
}
