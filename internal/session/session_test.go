package session

import (
	"fmt"
	"strings"
	"testing"
)

func TestSessionLifecycle(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	id1 := st.ActiveSessionID("cli_default")
	for i := 0; i < 10; i++ {
		if err := st.Append(id1, Message{Role: "user", Content: fmt.Sprintf("msg %d", i)}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}

	msgs, err := st.Load(id1)
	if err != nil || len(msgs) != 10 {
		t.Fatalf("Load got %d msgs, err=%v", len(msgs), err)
	}

	compacted, err := st.Compact(id1, "summary of earlier turns", 4)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if len(compacted) != 5 {
		t.Fatalf("expected 5 messages after compact, got %d", len(compacted))
	}

	id2 := st.NewSession("cli_default")
	if id2 == id1 {
		t.Fatalf("expected new session id")
	}
	if err := st.Resume("cli_default", id1); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got := st.ActiveSessionID("cli_default"); got != id1 {
		t.Fatalf("expected %s, got %s", id1, got)
	}

	// Timeline remains intact even after compaction
	tl, err := st.LoadTimeline(id1, 0)
	if err != nil || len(tl) != 10 {
		t.Fatalf("expected 10 permanent timeline msgs, got %d (err=%v)", len(tl), err)
	}

	// Token estimation & MicroPrune
	bigMsgs := []Message{
		{Role: "tool", Content: strings.Repeat("x", 600)},
		{Role: "tool", Content: "recent1"},
		{Role: "tool", Content: "recent2"},
	}
	pruned := MicroPrune(bigMsgs, 2)
	if len(pruned[0].Content) >= 600 || pruned[1].Content != "recent1" {
		t.Fatalf("MicroPrune failed: %+v", pruned)
	}
	if EstimateTextTokens("你好世界hello") <= 0 {
		t.Fatalf("expected positive token estimate")
	}
}
