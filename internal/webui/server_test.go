package webui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/millerled/pigo/internal/agent"
	"github.com/millerled/pigo/internal/config"
	"github.com/millerled/pigo/internal/memory"
	"github.com/millerled/pigo/internal/session"
	"github.com/millerled/pigo/internal/tools"
)

func TestWebUIServer(t *testing.T) {
	var turn int
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turn++
		w.Header().Set("Content-Type", "application/json")
		if turn == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{
					map[string]any{
						"finish_reason": "tool_calls",
						"message": map[string]any{
							"role":    "assistant",
							"content": "正在拆分检查步骤。",
							"tool_calls": []any{
								map[string]any{
									"id":   "tc_plan",
									"type": "function",
									"function": map[string]any{
										"name":      "update_plan",
										"arguments": `{"title":"控制台检查","steps":[{"title":"确认接口","status":"done"}],"note":"接口正常"}`,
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
						"role":              "assistant",
						"content":           "你好，这是桌面控制台测试回复",
						"reasoning_content": "RAW_REASONING_SHOULD_NOT_APPEAR",
					},
				},
			},
		})
	}))
	defer mockLLM.Close()

	home := t.TempDir()
	cfg := config.DefaultConfig(home)
	cfg.Model.Provider = "magpie"
	cfg.Model.Default = "m1"
	cfg.Providers = map[string]config.Provider{
		"magpie": {BaseURL: mockLLM.URL, Models: []string{"m1", "m2"}, Proxy: "direct"},
	}
	store, err := session.NewStore(home)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ag := agent.New(cfg, store, tools.NewRegistry(10000), memory.NewLoader("", nil), nil, nil, nil)
	srv := NewServer("127.0.0.1:0", ag)

	// 1. GET /
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "PiGo 控制台") {
		t.Fatalf("GET / failed: code=%d", rec.Code)
	}

	// 2. GET /api/state
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"magpie/m1"`) || !strings.Contains(rec.Body.String(), `"context_limit_tokens":458000`) || !strings.Contains(rec.Body.String(), `"tasks"`) {
		t.Fatalf("GET /api/state failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2b. GET /api/tasks and POST /api/tasks/cancel
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"tasks"`) {
		t.Fatalf("GET /api/tasks failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks/cancel", bytes.NewBufferString(`{"id":"all"}`)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"cancelled":0`) {
		t.Fatalf("POST /api/tasks/cancel failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. POST /api/model
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/model", bytes.NewBufferString(`{"model":"magpie/m2","global":true}`)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"magpie/m2"`) {
		t.Fatalf("POST /api/model failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. POST /api/chat SSE (non-streaming LLM with live plan event, no duplicate commentary or raw reasoning)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewBufferString(`{"text":"hi"}`)))
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "桌面控制台测试回复") || !strings.Contains(body, `"type":"plan"`) || !strings.Contains(body, `"plan":`) || strings.Contains(body, `"type":"commentary"`) || strings.Contains(body, "RAW_REASONING_SHOULD_NOT_APPEAR") {
		t.Fatalf("POST /api/chat failed: code=%d body=%s", rec.Code, body)
	}
}
