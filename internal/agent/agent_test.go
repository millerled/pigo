package agent

import (
	"context"
	"encoding/json"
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

func TestAgentToolLoopAndSlashCommands(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	_ = os.WriteFile(filepath.Join(work, "note.txt"), []byte("secret-word-42"), 0o644)

	var turn int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&turn, 1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{
					map[string]any{
						"finish_reason": "tool_calls",
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []any{
								map[string]any{
									"id":   "call_1",
									"type": "function",
									"function": map[string]any{
										"name":      "read_file",
										"arguments": `{"path":"note.txt"}`,
									},
								},
							},
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{
				map[string]any{
					"finish_reason": "stop",
					"message": map[string]any{
						"role":    "assistant",
						"content": "Read complete: secret-word-42",
					},
				},
			},
		})
	}))
	defer srv.Close()

	cfg := config.DefaultConfig(home)
	cfg.Model.Provider = "mock"
	cfg.Model.Default = "mock-model"
	cfg.Providers = map[string]config.Provider{
		"mock": {
			BaseURL: srv.URL,
			Models:  []string{"mock-model"},
			Proxy:   "direct",
		},
	}
	cfg.Tools.Cwd = work

	store, err := session.NewStore(home)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	reg := tools.NewRegistry(20000)
	reg.Register(&tools.ReadFileTool{Cwd: work})

	ag := New(cfg, store, reg, memory.NewLoader("", nil), nil, nil, nil)
	ctx := context.Background()

	// Slash command /status
	stOut, err := ag.HandleMessage(ctx, IncomingMessage{Channel: "cli", ChatID: "test", Text: "/status"})
	if err != nil || !strings.Contains(stOut, "Alloc=") {
		t.Fatalf("/status failed: err=%v out=%s", err, stOut)
	}

	// Tool-calling turn
	var progress []string
	reply, err := ag.HandleMessage(ctx, IncomingMessage{
		Channel: "cli", ChatID: "test", Text: "read note.txt",
		OnProgress: func(p string) { progress = append(progress, p) },
	})
	if err != nil || !strings.Contains(reply, "secret-word-42") {
		t.Fatalf("HandleMessage failed: err=%v reply=%s", err, reply)
	}
	if len(progress) == 0 || !strings.Contains(strings.Join(progress, "|"), "读取文件") {
		t.Fatalf("expected progress callback with tool label, got %v", progress)
	}
}

func TestRunLoopMaxTurnsWrapUpSynthesis(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	_ = os.WriteFile(filepath.Join(work, "info.txt"), []byte("hello-world"), 0o644)

	var callCount int32
	var sawLastTurnNudge atomic.Bool
	var wrapHasNoTools atomic.Bool
	var wrapHasPrompt atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&callCount, 1)
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		rawBytes, _ := json.Marshal(req)
		rawStr := string(rawBytes)

		if n == 3 && strings.Contains(rawStr, "[预算提醒] 这是最后 1 轮工具调用机会") {
			sawLastTurnNudge.Store(true)
		}

		w.Header().Set("Content-Type", "application/json")
		if n <= 3 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role":    "assistant",
						"content": "正在读取 info.txt",
						"tool_calls": []any{map[string]any{
							"id":   "call_" + string(rune('0'+n)),
							"type": "function",
							"function": map[string]any{
								"name":      "read_file",
								"arguments": `{"path":"info.txt"}`,
							},
						}},
					},
				}},
			})
			return
		}

		// Call 4 must be the mandatory no-tools wrap-up synthesis call.
		if toolsField, exists := req["tools"]; !exists || toolsField == nil {
			wrapHasNoTools.Store(true)
		} else if arr, ok := toolsField.([]any); ok && len(arr) == 0 {
			wrapHasNoTools.Store(true)
		}
		if strings.Contains(rawStr, "已达到本轮最大工具调用上限") {
			wrapHasPrompt.Store(true)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": "已查到关键内容：hello-world，剩余 1 步待确认。",
				},
			}},
		})
	}))
	defer srv.Close()

	cfg := config.DefaultConfig(home)
	cfg.Model.Provider = "mock"
	cfg.Model.Default = "mock-model"
	cfg.Model.MaxTurns = 3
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

	reply, err := ag.HandleMessage(context.Background(), IncomingMessage{
		Channel: "cli", ChatID: "wrap", Text: "check info.txt",
	})
	if err != nil {
		t.Fatalf("HandleMessage failed: %v", err)
	}
	if !sawLastTurnNudge.Load() {
		t.Fatalf("expected call 3 to receive final-turn budget nudge")
	}
	if !wrapHasNoTools.Load() {
		t.Fatalf("expected wrap-up call to omit tools")
	}
	if !wrapHasPrompt.Load() {
		t.Fatalf("expected wrap-up call to include max-turn synthesis prompt")
	}
	if !strings.Contains(reply, "hello-world") || !strings.Contains(reply, "已达到单轮工具调用上限（3 轮）") {
		t.Fatalf("unexpected wrap-up reply: %q", reply)
	}
	if strings.Contains(reply, "请简化任务或使用 /compact") {
		t.Fatalf("should not return old dead-end message: %q", reply)
	}
}

func TestRunLoopMaxTurnsWrapUpFallback(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	_ = os.WriteFile(filepath.Join(work, "cfg.txt"), []byte("ok"), 0o644)

	var callCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&callCount, 1)
		if n <= 2 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role":    "assistant",
						"content": "正在核查配置文件",
						"tool_calls": []any{map[string]any{
							"id":   "call_" + string(rune('0'+n)),
							"type": "function",
							"function": map[string]any{
								"name":      "read_file",
								"arguments": `{"path":"cfg.txt"}`,
							},
						}},
					},
				}},
			})
			return
		}
		http.Error(w, "upstream error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg := config.DefaultConfig(home)
	cfg.Model.Provider = "mock"
	cfg.Model.Default = "mock-model"
	cfg.Model.MaxTurns = 2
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

	reply, err := ag.HandleMessage(context.Background(), IncomingMessage{
		Channel: "cli", ChatID: "fallback", Text: "check cfg.txt",
	})
	if err != nil {
		t.Fatalf("HandleMessage failed: %v", err)
	}
	if !strings.Contains(reply, "正在核查配置文件") || !strings.Contains(reply, "已达到最大工具调用轮数上限（2 轮）") {
		t.Fatalf("expected fallback summary with progress and footer, got %q", reply)
	}
}
