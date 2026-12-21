package weixin

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/millerled/pigo/internal/agent"
	"github.com/millerled/pigo/internal/config"
	"github.com/millerled/pigo/internal/format"
)

type wxBurst struct {
	firstAt time.Time
	texts   []string
	medias  []string
	images  []string
	ctxTok  string
	timer   *time.Timer
}

type Adapter struct {
	cfg           config.WeixinConfig
	homeDir       string
	client        *Client
	ag            *agent.Agent
	mu            sync.Mutex
	sendLocks     map[string]*sync.Mutex
	typingRef     map[string]int
	contextTokens map[string]string
	typingTickets map[string]typingEntry
	dedup         map[string]time.Time
	allowSet      map[string]bool
	syncPath      string
	tokPath       string

	burstMu      sync.Mutex
	burstDelay   time.Duration
	burstMaxWait time.Duration
	bursts       map[string]*wxBurst
	onDispatch   func(ctx context.Context, senderID, text, mediaNote, ctxTok string)
}

type typingEntry struct {
	ticket    string
	expiresAt time.Time
}

func NewAdapter(cfg config.WeixinConfig, homeDir string, ag *agent.Agent) *Adapter {
	wxDir := filepath.Join(homeDir, "weixin")
	_ = os.MkdirAll(wxDir, 0o755)

	// Fallback to account.json if token/account_id omitted in config.yaml
	if cfg.Token == "" || cfg.AccountID == "" {
		if raw, err := os.ReadFile(filepath.Join(wxDir, "account.json")); err == nil {
			var creds AccountCreds
			if json.Unmarshal(raw, &creds) == nil {
				if cfg.Token == "" {
					cfg.Token = creds.Token
				}
				if cfg.AccountID == "" {
					cfg.AccountID = creds.AccountID
				}
				if cfg.BaseURL == "" && creds.BaseURL != "" {
					cfg.BaseURL = creds.BaseURL
				}
			}
		}
	}

	allow := make(map[string]bool)
	for _, u := range cfg.AllowFrom {
		u = strings.TrimSpace(u)
		if u != "" {
			allow[u] = true
		}
	}

	a := &Adapter{
		cfg:           cfg,
		homeDir:       homeDir,
		client:        NewClient(cfg.BaseURL, cfg.CDNBaseURL, cfg.Token, cfg.Proxy),
		ag:            ag,
		sendLocks:     make(map[string]*sync.Mutex),
		typingRef:     make(map[string]int),
		contextTokens: make(map[string]string),
		typingTickets: make(map[string]typingEntry),
		dedup:         make(map[string]time.Time),
		allowSet:      allow,
		syncPath:      filepath.Join(wxDir, "sync.json"),
		tokPath:       filepath.Join(wxDir, "context_tokens.json"),
		burstDelay:    1500 * time.Millisecond,
		burstMaxWait:  4000 * time.Millisecond,
		bursts:        make(map[string]*wxBurst),
	}
	a.loadContextTokens()
	return a
}

// SetBurstDelay configures the debounce delay for coalescing rapid consecutive WeChat messages.
func (a *Adapter) SetBurstDelay(d time.Duration) {
	a.burstMu.Lock()
	a.burstDelay = d
	if d*3 < a.burstMaxWait {
		a.burstMaxWait = d * 3
	}
	a.burstMu.Unlock()
}

func (a *Adapter) Name() string { return "weixin" }

func (a *Adapter) Start(ctx context.Context) error {
	if a.cfg.Token == "" {
		return fmt.Errorf("weixin enabled but token is empty (run `pigo auth weixin` or `pigo import-hermes`)")
	}

	syncBuf := a.loadSyncBuf()
	pollTimeout := 35 * time.Second
	failures := 0
	loggedConnected := false

	log.Printf("[weixin] iLink long-polling started (account=%s, base=%s)", safePrefix(a.cfg.AccountID, 10), a.client.baseURL)

	for ctx.Err() == nil {
		resp, err := a.client.GetUpdates(ctx, syncBuf, pollTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			failures++
			log.Printf("[weixin] getupdates error (%d): %v", failures, err)
			delay := 2 * time.Second
			if failures >= 3 {
				delay = 30 * time.Second
				failures = 0
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(delay):
			}
			continue
		}

		if sug, ok := resp["longpolling_timeout_ms"].(float64); ok && sug > 1000 {
			pollTimeout = time.Duration(sug) * time.Millisecond
		}

		ret := intVal(resp["ret"])
		errcode := intVal(resp["errcode"])
		if ret != 0 || errcode != 0 {
			errmsg, _ := resp["errmsg"].(string)
			if ret == -14 || errcode == -14 || ((ret == -2 || errcode == -2) && (strings.EqualFold(errmsg, "unknown error") || strings.EqualFold(errmsg, "prepare failed"))) {
				log.Printf("[weixin] session expired (ret=%d errcode=%d); backing off 60s", ret, errcode)
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(60 * time.Second):
				}
				continue
			}
			failures++
			log.Printf("[weixin] getupdates ret=%d errcode=%d errmsg=%s", ret, errcode, errmsg)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(5 * time.Second):
			}
			continue
		}

		failures = 0
		if !loggedConnected {
			loggedConnected = true
			log.Printf("[weixin] iLink getupdates OK (poll connected)")
		}
		if msgs, ok := resp["msgs"].([]any); ok {
			for _, raw := range msgs {
				if m, ok := raw.(map[string]any); ok {
					go a.handleInboundSafe(ctx, m)
				}
			}
		}
		if nextBuf, ok := resp["get_updates_buf"].(string); ok && nextBuf != "" && nextBuf != syncBuf {
			syncBuf = nextBuf
			a.saveSyncBuf(syncBuf)
		}
	}
	return nil
}

// SendTo delivers an outbound message (used by cron or proactive notifications).
func (a *Adapter) SendTo(ctx context.Context, userID, text string) error {
	a.mu.Lock()
	ctxTok := a.contextTokens[userID]
	a.mu.Unlock()
	return a.sendChunked(ctx, userID, text, ctxTok)
}

// SendMediaTo uploads and sends an image/file to userID via iLink.
func (a *Adapter) SendMediaTo(ctx context.Context, userID, filePath, caption string) error {
	slk := a.userSendLock(userID)
	slk.Lock()
	defer slk.Unlock()
	a.mu.Lock()
	ctxTok := a.contextTokens[userID]
	a.mu.Unlock()
	return a.client.SendMediaFile(ctx, userID, filePath, format.FormatForWeixin(caption), ctxTok)
}

func (a *Adapter) userSendLock(userID string) *sync.Mutex {
	a.mu.Lock()
	defer a.mu.Unlock()
	lk, ok := a.sendLocks[userID]
	if !ok {
		lk = &sync.Mutex{}
		a.sendLocks[userID] = lk
	}
	return lk
}

func (a *Adapter) acquireTyping(ctx context.Context, userID, ctxTok string) func() {
	ticket := a.getTypingTicket(ctx, userID, ctxTok)
	if ticket == "" {
		return func() {}
	}
	a.mu.Lock()
	a.typingRef[userID]++
	first := a.typingRef[userID] == 1
	a.mu.Unlock()
	if first {
		_ = a.client.SendTyping(ctx, userID, ticket, TypingStart)
	}
	return func() {
		a.mu.Lock()
		if a.typingRef[userID] > 0 {
			a.typingRef[userID]--
		}
		last := a.typingRef[userID] == 0
		a.mu.Unlock()
		if last {
			_ = a.client.SendTyping(context.Background(), userID, ticket, TypingStop)
		}
	}
}

func (a *Adapter) handleInboundSafe(ctx context.Context, msg map[string]any) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[weixin] panic recovered: %v", r)
		}
	}()
	a.handleInbound(ctx, msg)
}

func (a *Adapter) handleInbound(ctx context.Context, msg map[string]any) {
	senderID, _ := msg["from_user_id"].(string)
	senderID = strings.TrimSpace(senderID)
	if senderID == "" || senderID == a.cfg.AccountID {
		return
	}

	msgID := fmt.Sprintf("%v", msg["message_id"])
	hasReliableID := msgID != "" && msgID != "<nil>"
	if hasReliableID && a.isDuplicateTTL("id:"+senderID+":"+msgID, 5*time.Minute) {
		return
	}

	if !a.isAllowed(senderID) {
		log.Printf("[weixin] blocked unauthorized sender=%s", safePrefix(senderID, 10))
		return
	}

	ctxTok, _ := msg["context_token"].(string)
	if ctxTok != "" {
		a.setContextToken(senderID, ctxTok)
	}

	items, _ := msg["item_list"].([]any)
	text := extractText(items)
	// Only fall back to short content dedup when the platform did not supply a message_id,
	// and never swallow explicit stop/slash commands.
	if !hasReliableID && !shouldBypassBurst(text) && text != "" {
		sum := md5.Sum([]byte(text))
		if a.isDuplicateTTL("txt:"+senderID+":"+hex.EncodeToString(sum[:]), 15*time.Second) {
			return
		}
	}

	mediaNote, imgPaths := a.downloadMediaNotes(ctx, items)
	if text == "" && mediaNote == "" && len(imgPaths) == 0 {
		return
	}

	log.Printf("[weixin] inbound from=%s len=%d imgs=%d", safePrefix(senderID, 10), len(text), len(imgPaths))

	if shouldBypassBurst(text) {
		if strings.HasPrefix(strings.TrimSpace(text), "/") {
			a.flushBurst(ctx, senderID)
		} else {
			// Immediate stop word cancels any unsent buffered messages for this sender.
			a.dropBurst(senderID)
		}
		a.dispatchInbound(ctx, senderID, text, mediaNote, imgPaths, ctxTok)
		return
	}
	a.enqueueBurst(ctx, senderID, text, mediaNote, imgPaths, ctxTok)
}

func shouldBypassBurst(text string) bool {
	s := strings.ToLower(strings.TrimSpace(text))
	if strings.HasPrefix(s, "/") {
		return true
	}
	switch s {
	case "停", "停止", "别做了", "取消", "不用做了", "停下", "stop", "cancel":
		return true
	}
	return false
}

func (a *Adapter) enqueueBurst(ctx context.Context, senderID, text, mediaNote string, imgPaths []string, ctxTok string) {
	a.burstMu.Lock()
	delay := a.burstDelay
	maxWait := a.burstMaxWait
	if delay <= 0 {
		a.burstMu.Unlock()
		a.dispatchInbound(ctx, senderID, text, mediaNote, imgPaths, ctxTok)
		return
	}
	b, ok := a.bursts[senderID]
	if !ok {
		b = &wxBurst{firstAt: time.Now()}
		a.bursts[senderID] = b
	}
	if strings.TrimSpace(text) != "" {
		b.texts = append(b.texts, strings.TrimSpace(text))
	}
	if strings.TrimSpace(mediaNote) != "" {
		b.medias = append(b.medias, strings.TrimSpace(mediaNote))
	}
	if len(imgPaths) > 0 {
		b.images = append(b.images, imgPaths...)
	}
	if ctxTok != "" {
		b.ctxTok = ctxTok
	}
	if b.timer != nil {
		b.timer.Stop()
	}
	remaining := maxWait - time.Since(b.firstAt)
	if remaining < 0 {
		remaining = 0
	}
	wait := delay
	if remaining < wait {
		wait = remaining
	}
	b.timer = time.AfterFunc(wait, func() {
		a.flushBurst(ctx, senderID)
	})
	a.burstMu.Unlock()
}

func (a *Adapter) dropBurst(senderID string) {
	a.burstMu.Lock()
	if b, ok := a.bursts[senderID]; ok {
		if b.timer != nil {
			b.timer.Stop()
		}
		delete(a.bursts, senderID)
	}
	a.burstMu.Unlock()
}

func (a *Adapter) flushBurst(ctx context.Context, senderID string) {
	a.burstMu.Lock()
	b, ok := a.bursts[senderID]
	if !ok {
		a.burstMu.Unlock()
		return
	}
	if b.timer != nil {
		b.timer.Stop()
	}
	delete(a.bursts, senderID)
	text := strings.Join(b.texts, "\n")
	mediaNote := strings.Join(b.medias, "\n")
	imgPaths := append([]string(nil), b.images...)
	ctxTok := b.ctxTok
	a.burstMu.Unlock()

	if text == "" && mediaNote == "" && len(imgPaths) == 0 {
		return
	}
	go a.dispatchInbound(ctx, senderID, text, mediaNote, imgPaths, ctxTok)
}

func (a *Adapter) dispatchInbound(ctx context.Context, senderID, text, mediaNote string, imgPaths []string, ctxTok string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[weixin] panic recovered: %v", r)
		}
	}()
	if a.onDispatch != nil {
		a.onDispatch(ctx, senderID, text, mediaNote, ctxTok)
		return
	}
	a.processInbound(ctx, senderID, text, mediaNote, imgPaths, ctxTok)
}

func (a *Adapter) processInbound(ctx context.Context, senderID, text, mediaNote string, imgPaths []string, ctxTok string) {
	// Typing indicator (reference-counted across concurrent turns)
	releaseTyping := a.acquireTyping(ctx, senderID, ctxTok)
	defer releaseTyping()

	// Antigravity/Codex-style live plan & phase commentary in WeChat (no raw chain-of-thought or tool spam).
	var progMu sync.Mutex
	var lastSentAt time.Time
	var lastSentText string
	sentCount := 0
	planSends := 0
	hasSentPlan := false
	lastPlanDone := -1

	reply, err := a.ag.HandleMessage(ctx, agent.IncomingMessage{
		Channel:    "weixin",
		ChatID:     senderID,
		UserID:     senderID,
		Text:       text,
		MediaInfo:  mediaNote,
		ImagePaths: imgPaths,
		OnProgressEvent: func(ev agent.ProgressEvent) {
			var toSend string
			progMu.Lock()
			now := time.Now()
			switch ev.Kind {
			case "plan":
				if ev.Plan != nil {
					done, total := agent.PlanDoneCount(*ev.Plan)
					// Single-step plans are not worth a chat message.
					if total > 1 && planSends < 3 &&
						(!hasSentPlan || (done > lastPlanDone && done < total && now.Sub(lastSentAt) >= 2*time.Second)) {
						if compact := agent.FormatPlanCompact(*ev.Plan); compact != "" {
							hasSentPlan = true
							lastPlanDone = done
							planSends++
							toSend = compact
						}
					}
				}
			case "commentary":
				c := strings.TrimSpace(ev.Commentary)
				if c != "" && sentCount < 4 && (lastSentAt.IsZero() || now.Sub(lastSentAt) >= 4*time.Second) {
					toSend = "💬 " + c
				}
			}
			if toSend != "" && toSend == lastSentText {
				toSend = ""
			}
			if toSend != "" {
				sentCount++
				lastSentAt = now
				lastSentText = toSend
			}
			progMu.Unlock()

			if toSend != "" {
				if sendErr := a.sendChunked(ctx, senderID, toSend, ctxTok); sendErr != nil {
					log.Printf("[weixin] send progress failed: %v", sendErr)
				}
			}
		},
	})
	if err != nil {
		reply = fmt.Sprintf("处理失败：%v", err)
	}
	if strings.TrimSpace(reply) == "" {
		return
	}
	if err := a.sendChunked(ctx, senderID, reply, ctxTok); err != nil {
		log.Printf("[weixin] send reply failed: %v", err)
	}
}

func (a *Adapter) sendChunked(ctx context.Context, toUserID, text, ctxTok string) error {
	slk := a.userSendLock(toUserID)
	slk.Lock()
	defer slk.Unlock()
	text = format.FormatForWeixin(text)
	chunks := SplitMarkdownChunks(text, 1800)
	for i, chunk := range chunks {
		if i > 0 {
			time.Sleep(800 * time.Millisecond)
		}
		clientID := fmt.Sprintf("pigo-%d-%d", time.Now().UnixNano(), i)
		var lastErr error
		for attempt := 0; attempt < 3; attempt++ {
			resp, err := a.client.SendText(ctx, toUserID, chunk, ctxTok, clientID)
			if err == nil && intVal(resp["ret"]) == 0 && intVal(resp["errcode"]) == 0 {
				lastErr = nil
				break
			}
			if err != nil {
				lastErr = err
			} else {
				lastErr = fmt.Errorf("iLink send ret=%d errcode=%d errmsg=%v", intVal(resp["ret"]), intVal(resp["errcode"]), resp["errmsg"])
			}
			time.Sleep(1500 * time.Millisecond)
		}
		if lastErr != nil {
			return lastErr
		}
	}
	return nil
}

func (a *Adapter) downloadMediaNotes(ctx context.Context, items []any) (string, []string) {
	cacheDir := filepath.Join(a.homeDir, "cache", "weixin")
	var notes []string
	var images []string
	for _, raw := range items {
		it, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		itemType := intVal(it["type"])
		var key, ext string
		switch itemType {
		case ItemImage:
			key, ext = "image_item", ".jpg"
		case ItemFile:
			key, ext = "file_item", ".bin"
		case ItemVideo:
			key, ext = "video_item", ".mp4"
		default:
			continue
		}
		sub, _ := it[key].(map[string]any)
		if sub == nil {
			continue
		}
		if fn, _ := sub["file_name"].(string); fn != "" && itemType == ItemFile {
			ext = "_" + filepath.Base(fn)
		}
		media, _ := sub["media"].(map[string]any)
		if media == nil {
			continue
		}
		eqp, _ := media["encrypt_query_param"].(string)
		aesKey, _ := media["aes_key"].(string)
		fullURL, _ := media["full_url"].(string)
		data, err := a.client.DownloadAndDecryptMedia(ctx, eqp, aesKey, fullURL)
		if err != nil {
			continue
		}
		_ = os.MkdirAll(cacheDir, 0o755)
		outPath := filepath.Join(cacheDir, fmt.Sprintf("wx_%d%s", time.Now().UnixNano(), ext))
		if os.WriteFile(outPath, data, 0o644) == nil {
			notes = append(notes, fmt.Sprintf("[用户发送了文件，已保存到 %s (%d bytes)]", outPath, len(data)))
			if itemType == ItemImage {
				images = append(images, outPath)
			}
		}
	}
	return strings.Join(notes, "\n"), images
}

func (a *Adapter) getTypingTicket(ctx context.Context, userID, ctxTok string) string {
	a.mu.Lock()
	if ent, ok := a.typingTickets[userID]; ok && time.Now().Before(ent.expiresAt) {
		a.mu.Unlock()
		return ent.ticket
	}
	a.mu.Unlock()

	ticket, err := a.client.GetConfig(ctx, userID, ctxTok)
	if err != nil || ticket == "" {
		return ""
	}
	a.mu.Lock()
	a.typingTickets[userID] = typingEntry{ticket: ticket, expiresAt: time.Now().Add(10 * time.Minute)}
	a.mu.Unlock()
	return ticket
}

func (a *Adapter) isAllowed(senderID string) bool {
	if strings.EqualFold(a.cfg.DMPolicy, "open") {
		return true
	}
	if len(a.allowSet) == 0 {
		return false
	}
	return a.allowSet[senderID]
}

func (a *Adapter) isDuplicateTTL(key string, ttl time.Duration) bool {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, exp := range a.dedup {
		if now.After(exp) {
			delete(a.dedup, k)
		}
	}
	if _, ok := a.dedup[key]; ok {
		return true
	}
	a.dedup[key] = now.Add(ttl)
	return false
}

func (a *Adapter) loadSyncBuf() string {
	raw, err := os.ReadFile(a.syncPath)
	if err != nil {
		return ""
	}
	var m map[string]string
	if json.Unmarshal(raw, &m) == nil {
		return m["get_updates_buf"]
	}
	return ""
}

func (a *Adapter) saveSyncBuf(buf string) {
	b, _ := json.Marshal(map[string]string{"get_updates_buf": buf})
	tmp := a.syncPath + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, a.syncPath)
	}
}

func (a *Adapter) loadContextTokens() {
	raw, err := os.ReadFile(a.tokPath)
	if err != nil {
		return
	}
	var m map[string]string
	if json.Unmarshal(raw, &m) == nil && m != nil {
		a.contextTokens = m
	}
}

func (a *Adapter) setContextToken(userID, tok string) {
	a.mu.Lock()
	if a.contextTokens[userID] == tok {
		a.mu.Unlock()
		return
	}
	a.contextTokens[userID] = tok
	b, _ := json.MarshalIndent(a.contextTokens, "", "  ")
	a.mu.Unlock()

	tmp := a.tokPath + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, a.tokPath)
	}
}

func extractText(items []any) string {
	for _, raw := range items {
		it, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if intVal(it["type"]) == ItemText {
			ti, _ := it["text_item"].(map[string]any)
			txt, _ := ti["text"].(string)
			if ref, _ := it["ref_msg"].(map[string]any); ref != nil {
				title, _ := ref["title"].(string)
				if title != "" {
					return fmt.Sprintf("[引用: %s]\n%s", title, txt)
				}
			}
			return txt
		}
	}
	for _, raw := range items {
		it, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if intVal(it["type"]) == ItemVoice {
			vi, _ := it["voice_item"].(map[string]any)
			if txt, _ := vi["text"].(string); txt != "" {
				return "[微信语音转写] " + txt
			}
		}
	}
	return ""
}

// SplitMarkdownChunks splits text into chunks <= maxLen without breaking lines mid-way when avoidable.
func SplitMarkdownChunks(text string, maxLen int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if len([]rune(text)) <= maxLen {
		return []string{text}
	}
	var chunks []string
	var cur strings.Builder
	curLen := 0
	for _, line := range strings.Split(text, "\n") {
		lLen := len([]rune(line)) + 1
		if curLen > 0 && curLen+lLen > maxLen {
			chunks = append(chunks, strings.TrimSpace(cur.String()))
			cur.Reset()
			curLen = 0
		}
		if lLen > maxLen {
			runes := []rune(line)
			for len(runes) > maxLen {
				chunks = append(chunks, string(runes[:maxLen]))
				runes = runes[maxLen:]
			}
			if len(runes) > 0 {
				cur.WriteString(string(runes))
				cur.WriteByte('\n')
				curLen = len(runes) + 1
			}
			continue
		}
		cur.WriteString(line)
		cur.WriteByte('\n')
		curLen += lLen
	}
	if cur.Len() > 0 {
		chunks = append(chunks, strings.TrimSpace(cur.String()))
	}
	return chunks
}

func intVal(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	default:
		return 0
	}
}

func safePrefix(s string, n int) string {
	if s == "" {
		return "?"
	}
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
