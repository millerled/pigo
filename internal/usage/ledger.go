package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Record represents a single LLM API call's token usage for PiGo.
type Record struct {
	TS               string `json:"ts"`
	Agent            string `json:"agent"`
	Channel          string `json:"channel,omitempty"`
	Provider         string `json:"provider,omitempty"`
	Model            string `json:"model"`
	PromptTokens     int    `json:"prompt_tokens"`
	CacheReadTokens  int    `json:"cache_read_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
	TotalTokens      int    `json:"total_tokens"`
}

// Ledger appends usage records to <homeDir>/usage.jsonl safely.
type Ledger struct {
	path string
	mu   sync.Mutex
}

func NewLedger(homeDir string) *Ledger {
	return &Ledger{
		path: filepath.Join(homeDir, "usage.jsonl"),
	}
}

func (l *Ledger) Append(rec Record) error {
	if l == nil || l.path == "" {
		return nil
	}
	if rec.TS == "" {
		rec.TS = time.Now().Format(time.RFC3339)
	}
	if rec.Agent == "" {
		rec.Agent = "PiGo"
	}
	if rec.TotalTokens <= 0 {
		rec.TotalTokens = rec.PromptTokens + rec.CompletionTokens
	}
	if rec.TotalTokens <= 0 {
		return nil
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return err
}
