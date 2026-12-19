package usage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLedgerAppend(t *testing.T) {
	dir := t.TempDir()
	l := NewLedger(dir)
	if err := l.Append(Record{
		Channel:          "webui",
		Provider:         "magpie",
		Model:            "auto/deepseek-v4.1-flash",
		PromptTokens:     120,
		CacheReadTokens:  40,
		CompletionTokens: 30,
	}); err != nil {
		t.Fatalf("Append failed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "usage.jsonl"))
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	s := string(raw)
	if !strings.Contains(s, `"agent":"PiGo"`) || !strings.Contains(s, `"total_tokens":150`) {
		t.Fatalf("unexpected usage.jsonl content: %s", s)
	}
}
