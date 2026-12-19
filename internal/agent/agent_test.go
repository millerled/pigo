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
