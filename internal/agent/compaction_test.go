package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/millerled/pigo/internal/config"
	"github.com/millerled/pigo/internal/memory"
	"github.com/millerled/pigo/internal/session"
	"github.com/millerled/pigo/internal/tools"
)

func TestMidnightIdleCompactionRule(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)

	// Case 1: last activity 23:30 on Dec 16, now 01:00 on Dec 17 -> >=1h past midnight -> true
	meta1 := session.ChatMeta{
		LastActivityAt: time.Date(2026, 12, 16, 23, 30, 0, 0, loc),
	}
	now1 := time.Date(2026, 12, 17, 1, 0, 0, 0, loc)
	if !shouldRunMidnightCompact(meta1, now1, 60) {
		t.Fatalf("expected midnight compact at 01:00 when last activity was 23:30")
	}

	// Case 2: last activity 00:25 on Dec 17, now 01:00 -> only 35m idle -> false
	meta2 := session.ChatMeta{
		LastActivityAt: time.Date(2026, 12, 17, 0, 25, 0, 0, loc),
	}
	if shouldRunMidnightCompact(meta2, now1, 60) {
		t.Fatalf("expected false when only 35m idle after 00:25")
	}

	// Case 3: same meta2 at 01:26 -> 61m idle -> true
	now2 := time.Date(2026, 12, 17, 1, 26, 0, 0, loc)
	if !shouldRunMidnightCompact(meta2, now2, 60) {
		t.Fatalf("expected true when 61m idle after 00:25")
	}

	// Case 4: already compacted today -> false
	meta2.LastMidnightCompactDate = "2026-12-17"
	if shouldRunMidnightCompact(meta2, now2, 60) {
		t.Fatalf("expected false when already compacted today")
	}
}

func TestAgentPromptHotReloadAndCompaction(t *testing.T) {
	home := t.TempDir()
	agentMD := filepath.Join(home, "AGENT.md")
	_ = os.WriteFile(agentMD, []byte("PROMPT_V1"), 0o644)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{
				map[string]any{
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "1. 核心结论：测试摘要"},
				},
			},
		})
	}))
	defer srv.Close()

	cfg := config.DefaultConfig(home)
	cfg.AgentPromptFile = agentMD
	cfg.Model.Provider = "mock"
	cfg.Model.Default = "m1"
	cfg.Providers = map[string]config.Provider{
		"mock": {BaseURL: srv.URL, Models: []string{"m1"}, Proxy: "direct"},
	}
	store, _ := session.NewStore(home)
	ag := New(cfg, store, tools.NewRegistry(10000), memory.NewLoader("", nil), nil, nil, nil)

	if p := ag.buildSystemPrompt("webui"); !strings.Contains(p, "PROMPT_V1") {
		t.Fatalf("expected PROMPT_V1 in system prompt")
	}

	// Update AGENT.md with newer modTime and verify hot-reload without restart
	time.Sleep(20 * time.Millisecond)
	_ = os.WriteFile(agentMD, []byte("PROMPT_V2_EVOLVED"), 0o644)
	if p := ag.buildSystemPrompt("webui"); !strings.Contains(p, "PROMPT_V2_EVOLVED") {
		t.Fatalf("expected hot-reloaded PROMPT_V2_EVOLVED")
	}

	// Test CompactChat preserves permanent timeline
	sessID := store.ActiveSessionID("main")
	for i := 0; i < 16; i++ {
		_ = store.Append(sessID, session.Message{Role: "user", Content: "hello"})
	}
	msg, err := ag.CompactChat(context.Background(), "main")
	if err != nil || !strings.Contains(msg, "已沉淀记忆并压缩") {
		t.Fatalf("CompactChat failed: err=%v msg=%s", err, msg)
	}
	tl, _ := store.LoadTimeline(sessID, 0)
	if len(tl) != 17 { // 16 user msgs + 1 compaction marker
		t.Fatalf("expected 17 permanent timeline items, got %d", len(tl))
	}
}
