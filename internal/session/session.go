package session

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ToolCall mirrors OpenAI tool_call structure.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// PlanStep represents a single step in an Antigravity-style task checklist.
type PlanStep struct {
	Title  string `json:"title"`
	Status string `json:"status"` // pending | in_progress | done | skipped | failed
}

// PlanState represents the current multi-step checklist for a turn or background task.
type PlanState struct {
	Title     string     `json:"title,omitempty"`
	Steps     []PlanStep `json:"steps"`
	Note      string     `json:"note,omitempty"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// Message is one turn/record in a JSONL session.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
	Channel    string     `json:"channel,omitempty"`
	EventType  string     `json:"event_type,omitempty"` // "" or "compaction"
	ReplyTo    string     `json:"reply_to,omitempty"`
	TaskID     string     `json:"task_id,omitempty"`
	Plan       *PlanState `json:"plan,omitempty"`
	Updates    []string   `json:"updates,omitempty"`
	ImagePaths []string   `json:"image_paths,omitempty"`
	Timestamp  time.Time  `json:"ts"`
}

type ChatMeta struct {
	ActiveSessionID         string    `json:"active_session_id"`
	ModelOverride           string    `json:"model_override,omitempty"`
	LastActivityAt          time.Time `json:"last_activity_at,omitempty"`
	LastMidnightCompactDate string    `json:"last_midnight_compact_date,omitempty"`
	LastPromptTokens        int       `json:"last_prompt_tokens,omitempty"`
}

// SessionInfo summarizes a stored session for /resume.
type SessionInfo struct {
	ID        string
	ChatKey   string
	UpdatedAt time.Time
	Messages  int
	Preview   string
}

// Store manages append-only JSONL sessions, permanent timelines, and per-chat state.
type Store struct {
	dir       string
	indexPath string
	mu        sync.Mutex
	fileMu    sync.Mutex
	chatLocks map[string]*sync.Mutex
	index     map[string]ChatMeta
}

// NewStore creates a session Store under <homeDir>/sessions.
func NewStore(homeDir string) (*Store, error) {
	dir := filepath.Join(homeDir, "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		dir:       dir,
		indexPath: filepath.Join(dir, "index.json"),
		chatLocks: make(map[string]*sync.Mutex),
		index:     make(map[string]ChatMeta),
	}
	s.loadIndex()
	return s, nil
}

// ChatLock returns a per-chat mutex so messages for the same chat serialize cleanly.
func (s *Store) ChatLock(chatKey string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	lk, ok := s.chatLocks[chatKey]
	if !ok {
		lk = &sync.Mutex{}
		s.chatLocks[chatKey] = lk
	}
	return lk
}

func (s *Store) loadIndex() {
	raw, err := os.ReadFile(s.indexPath)
	if err != nil {
		return
	}
	_ = json.Unmarshal(raw, &s.index)
	if s.index == nil {
		s.index = make(map[string]ChatMeta)
	}
}

func (s *Store) saveIndexLocked() error {
	raw, err := json.MarshalIndent(s.index, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(s.indexPath, raw)
}

func sanitizeKey(k string) string {
	var sb strings.Builder
	for _, r := range k {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	res := sb.String()
	if res == "" {
		return "default"
	}
	if len(res) > 64 {
		res = res[:64]
	}
	return res
}

// GetMeta returns a copy of ChatMeta for chatKey.
func (s *Store) GetMeta(chatKey string) ChatMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.index[chatKey]
}

// AllChatKeys returns all known chat keys in the index.
func (s *Store) AllChatKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.index))
	for k := range s.index {
		out = append(out, k)
	}
	return out
}

// MarkMidnightCompacted records the YYYY-MM-DD date of the last midnight idle compaction.
func (s *Store) MarkMidnightCompacted(chatKey, dateStr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	meta := s.index[chatKey]
	meta.LastMidnightCompactDate = dateStr
	s.index[chatKey] = meta
	_ = s.saveIndexLocked()
}

// SetLastPromptTokens stores the most recent prompt_tokens reported by the LLM API.
func (s *Store) SetLastPromptTokens(chatKey string, tokens int) {
	if tokens <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	meta := s.index[chatKey]
	meta.LastPromptTokens = tokens
	s.index[chatKey] = meta
	_ = s.saveIndexLocked()
}

// TouchActivity updates LastActivityAt for chatKey.
func (s *Store) TouchActivity(chatKey string, ts time.Time) {
	if ts.IsZero() {
		ts = time.Now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	meta := s.index[chatKey]
	meta.LastActivityAt = ts
	s.index[chatKey] = meta
	_ = s.saveIndexLocked()
}

// ActiveSessionID returns the current session ID for chatKey, creating one if absent.
func (s *Store) ActiveSessionID(chatKey string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if meta, ok := s.index[chatKey]; ok && meta.ActiveSessionID != "" {
		return meta.ActiveSessionID
	}
	id := fmt.Sprintf("%s_%s", sanitizeKey(chatKey), time.Now().Format("20060102-150405"))
	s.index[chatKey] = ChatMeta{ActiveSessionID: id}
	_ = s.saveIndexLocked()
	return id
}

// NewSession starts a fresh session for chatKey, preserving its model override.
func (s *Store) NewSession(chatKey string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	meta := s.index[chatKey]
	id := fmt.Sprintf("%s_%s", sanitizeKey(chatKey), time.Now().Format("20060102-150405.000"))
	id = strings.ReplaceAll(id, ".", "_")
	meta.ActiveSessionID = id
	meta.LastPromptTokens = 0
	s.index[chatKey] = meta
	_ = s.saveIndexLocked()
	return id
}

// Resume switches chatKey's active session to sessionID if the file exists.
func (s *Store) Resume(chatKey, sessionID string) error {
	path := s.sessionPath(sessionID)
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("session %q not found", sessionID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	meta := s.index[chatKey]
	meta.ActiveSessionID = sessionID
	s.index[chatKey] = meta
	return s.saveIndexLocked()
}

// ModelOverride returns the per-chat model override, or empty string if using default.
func (s *Store) ModelOverride(chatKey string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.index[chatKey].ModelOverride
}

// SetModelOverride sets or clears the per-chat model override.
func (s *Store) SetModelOverride(chatKey, modelSpec string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	meta := s.index[chatKey]
	if meta.ActiveSessionID == "" {
		meta.ActiveSessionID = fmt.Sprintf("%s_%s", sanitizeKey(chatKey), time.Now().Format("20060102-150405"))
	}
	meta.ModelOverride = strings.TrimSpace(modelSpec)
	s.index[chatKey] = meta
	return s.saveIndexLocked()
}

func (s *Store) sessionPath(sessionID string) string {
	return filepath.Join(s.dir, sanitizeKey(sessionID)+".jsonl")
}

func (s *Store) timelinePath(sessionID string) string {
	return filepath.Join(s.dir, sanitizeKey(sessionID)+".timeline.jsonl")
}

// Load reads all active LLM context messages in a session JSONL file.
func (s *Store) Load(sessionID string) ([]Message, error) {
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	return readJSONL(s.sessionPath(sessionID))
}

// LoadTimeline reads the permanent display timeline (up to limit recent messages; 0 = all).
// Falls back to Load(sessionID) for sessions created before timeline separation.
func (s *Store) LoadTimeline(sessionID string, limit int) ([]Message, error) {
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	tlPath := s.timelinePath(sessionID)
	msgs, err := readJSONL(tlPath)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		// Fallback to active context if no timeline file exists yet
		if _, statErr := os.Stat(tlPath); os.IsNotExist(statErr) {
			ctxMsgs, err := readJSONL(s.sessionPath(sessionID))
			if err != nil {
				return nil, err
			}
			for _, m := range ctxMsgs {
				if (m.Role == "user" || m.Role == "assistant") && strings.TrimSpace(m.Content) != "" {
					msgs = append(msgs, m)
				}
			}
		}
	}
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	return msgs, nil
}

func readJSONL(path string) ([]Message, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var msgs []Message
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var m Message
		if err := json.Unmarshal([]byte(line), &m); err == nil {
			msgs = append(msgs, m)
		}
	}
	return msgs, scanner.Err()
}

// Append writes one or more messages to the active context JSONL and mirrors displayable turns to timeline.jsonl.
func (s *Store) Append(sessionID string, msgs ...Message) error {
	if len(msgs) == 0 {
		return nil
	}
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	if err := appendJSONL(s.sessionPath(sessionID), msgs...); err != nil {
		return err
	}
	var tlMsgs []Message
	for _, m := range msgs {
		if (m.Role == "user" || m.Role == "assistant") && strings.TrimSpace(m.Content) != "" {
			if m.Timestamp.IsZero() {
				m.Timestamp = time.Now()
			}
			tlMsgs = append(tlMsgs, m)
		}
	}
	if len(tlMsgs) > 0 {
		_ = appendJSONL(s.timelinePath(sessionID), tlMsgs...)
	}
	return nil
}

// AppendContextOnly appends messages to the active context JSONL without mirroring to timeline.jsonl.
func (s *Store) AppendContextOnly(sessionID string, msgs ...Message) error {
	if len(msgs) == 0 {
		return nil
	}
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	return appendJSONL(s.sessionPath(sessionID), msgs...)
}

// AppendTimelineOnly appends a display-only message (e.g. compaction divider or cron card) to timeline.jsonl.
func (s *Store) AppendTimelineOnly(sessionID string, msgs ...Message) error {
	if len(msgs) == 0 {
		return nil
	}
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	return appendJSONL(s.timelinePath(sessionID), msgs...)
}

func appendJSONL(path string, msgs ...Message) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	for _, m := range msgs {
		if m.Timestamp.IsZero() {
			m.Timestamp = time.Now()
		}
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if _, err := f.Write(append(b, '\n')); err != nil {
			return err
		}
	}
	return nil
}

// Compact archives the existing context JSONL as .precompact.* and rewrites active context with a summary + recent tail.
// The permanent .timeline.jsonl is NEVER truncated.
func (s *Store) Compact(sessionID, summary string, keepRecent int) ([]Message, error) {
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	msgs, err := readJSONL(s.sessionPath(sessionID))
	if err != nil {
		return nil, err
	}
	if len(msgs) <= keepRecent {
		return msgs, nil
	}
	origPath := s.sessionPath(sessionID)
	if raw, err := os.ReadFile(origPath); err == nil {
		bakPath := filepath.Join(s.dir, fmt.Sprintf("%s.precompact.%s.jsonl", sanitizeKey(sessionID), time.Now().Format("20060102-150405")))
		_ = os.WriteFile(bakPath, raw, 0o644)
	}

	// Ensure we don't split inside a tool_call -> tool_result sequence
	cut := len(msgs) - keepRecent
	for cut > 0 && msgs[cut].Role == "tool" {
		cut--
	}
	if cut <= 0 {
		return msgs, nil
	}

	compacted := make([]Message, 0, 1+len(msgs)-cut)
	compacted = append(compacted, Message{
		Role:      "user",
		Content:   "[Compacted Conversation Summary]\n" + strings.TrimSpace(summary),
		Timestamp: time.Now(),
	})
	compacted = append(compacted, msgs[cut:]...)

	var buf strings.Builder
	for _, m := range compacted {
		b, err := json.Marshal(m)
		if err != nil {
			return nil, err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := atomicWrite(origPath, []byte(buf.String())); err != nil {
		return nil, err
	}
	return compacted, nil
}

// ListSessions returns up to limit recent sessions, optionally filtered by chatKey prefix.
func (s *Store) ListSessions(chatKeyPrefix string, limit int) []SessionInfo {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil
	}
	prefix := ""
	if chatKeyPrefix != "" {
		prefix = sanitizeKey(chatKeyPrefix) + "_"
	}
	var out []SessionInfo
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") || strings.Contains(e.Name(), ".precompact.") || strings.HasSuffix(e.Name(), ".timeline.jsonl") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".jsonl")
		if prefix != "" && !strings.HasPrefix(id, prefix) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		msgs, _ := s.Load(id)
		preview := ""
		for _, m := range msgs {
			if m.Role == "user" && m.Content != "" && !strings.HasPrefix(m.Content, "[Compacted") {
				preview = strings.ReplaceAll(m.Content, "\n", " ")
				if len(preview) > 60 {
					preview = preview[:57] + "..."
				}
				break
			}
		}
		out = append(out, SessionInfo{
			ID:        id,
			UpdatedAt: info.ModTime(),
			Messages:  len(msgs),
			Preview:   preview,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// EstimateTextTokens estimates token count for a string (CJK ~0.7 tok/rune, ASCII ~0.25 tok/rune).
func EstimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	cjk := 0
	ascii := 0
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			cjk++
		}
	}
	n := int(float64(cjk)*0.72 + float64(ascii)*0.27)
	if n == 0 && utf8.RuneCountInString(s) > 0 {
		return 1
	}
	return n
}

// EstimateTokens estimates total tokens across a message slice.
func EstimateTokens(msgs []Message) int {
	total := 0
	for _, m := range msgs {
		total += 6 + EstimateTextTokens(m.Content)
		for _, tc := range m.ToolCalls {
			total += 8 + EstimateTextTokens(tc.Function.Name) + EstimateTextTokens(tc.Function.Arguments)
		}
	}
	return total
}

// MicroPrune returns a shallow copy where old large tool outputs (before the last keepRecentToolTurns)
// are trimmed to a short stub for LLM submission without mutating disk history.
func MicroPrune(msgs []Message, keepRecentToolTurns int) []Message {
	if keepRecentToolTurns <= 0 {
		keepRecentToolTurns = 6
	}
	toolSeen := 0
	cutoff := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "tool" {
			toolSeen++
			if toolSeen > keepRecentToolTurns {
				cutoff = i
				break
			}
		}
	}
	if cutoff < 0 {
		return msgs
	}
	out := make([]Message, len(msgs))
	copy(out, msgs)
	for i := 0; i <= cutoff; i++ {
		if out[i].Role == "tool" && len(out[i].Content) > 400 {
			out[i].Content = out[i].Content[:260] + "\n... [micro-pruned older tool output]"
		}
	}
	return out
}

// TotalChars estimates the character count of a message slice.
func TotalChars(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Content)
		for _, tc := range m.ToolCalls {
			n += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
	}
	return n
}

func atomicWrite(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
