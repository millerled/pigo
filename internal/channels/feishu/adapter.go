package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/larksuite/oapi-sdk-go/v3/ws"
	"github.com/millerled/pigo/internal/agent"
	"github.com/millerled/pigo/internal/config"
	"github.com/millerled/pigo/internal/format"
	"github.com/millerled/pigo/internal/llm"
	"github.com/millerled/pigo/internal/session"
)

type Adapter struct {
	cfg       config.FeishuConfig
	ag        *agent.Agent
	apiClient *lark.Client
	allowSet  map[string]bool
	mu        sync.Mutex
	dedup     map[string]time.Time
}

func NewAdapter(cfg config.FeishuConfig, ag *agent.Agent) *Adapter {
	allow := make(map[string]bool)
	for _, u := range cfg.AllowFrom {
		u = strings.TrimSpace(u)
		if u != "" {
			allow[u] = true
		}
	}
	return &Adapter{
		cfg:       cfg,
		ag:        ag,
		apiClient: lark.NewClient(cfg.AppID, cfg.AppSecret, lark.WithLogLevel(larkcore.LogLevelWarn), lark.WithHttpClient(llm.NewHTTPClient(cfg.Proxy, 30*time.Second))),
		allowSet:  allow,
		dedup:     make(map[string]time.Time),
	}
}

func (a *Adapter) Name() string { return "feishu" }

func (a *Adapter) Start(ctx context.Context) error {
	if a.cfg.AppID == "" || a.cfg.AppSecret == "" {
		return fmt.Errorf("feishu enabled but app_id/app_secret missing")
	}

	handler := dispatcher.NewEventDispatcher("", "").
		OnP2MessageReceiveV1(func(evCtx context.Context, event *larkim.P2MessageReceiveV1) error {
			go a.handleEventSafe(ctx, event)
			return nil
		})

	wsCli := ws.NewClient(
		a.cfg.AppID,
		a.cfg.AppSecret,
		ws.WithEventHandler(handler),
		ws.WithLogLevel(larkcore.LogLevelWarn),
		ws.WithAutoReconnect(true),
	)

	log.Printf("[feishu] WebSocket long-connection starting (app_id=%s)", safePrefix(a.cfg.AppID, 12))
	return wsCli.Start(ctx)
}

func (a *Adapter) SendTo(ctx context.Context, chatID, text string) error {
	_, err := a.sendTextOrCard(ctx, chatID, text)
	return err
}

// SendMediaTo uploads an image or file to Feishu and sends it to chatID.
func (a *Adapter) SendMediaTo(ctx context.Context, chatID, filePath, caption string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp":
		upResp, err := a.apiClient.Im.Image.Create(ctx, larkim.NewCreateImageReqBuilder().
			Body(larkim.NewCreateImageReqBodyBuilder().
				ImageType("message").
				Image(f).
				Build()).
			Build())
		if err != nil {
			return fmt.Errorf("feishu upload image: %w", err)
		}
		if !upResp.Success() || upResp.Data == nil || upResp.Data.ImageKey == nil {
			return fmt.Errorf("feishu upload image code=%d msg=%s", upResp.Code, upResp.Msg)
		}
		contentBytes, _ := json.Marshal(map[string]string{"image_key": *upResp.Data.ImageKey})
		msgResp, err := a.apiClient.Im.Message.Create(ctx, larkim.NewCreateMessageReqBuilder().
			ReceiveIdType("chat_id").
			Body(larkim.NewCreateMessageReqBodyBuilder().
				ReceiveId(chatID).
				MsgType("image").
				Content(string(contentBytes)).
				Build()).
			Build())
		if err != nil {
			return err
		}
		if !msgResp.Success() {
			return fmt.Errorf("feishu send image code=%d msg=%s", msgResp.Code, msgResp.Msg)
		}
	default:
		upResp, err := a.apiClient.Im.File.Create(ctx, larkim.NewCreateFileReqBuilder().
			Body(larkim.NewCreateFileReqBodyBuilder().
				FileType("stream").
				FileName(filepath.Base(filePath)).
				File(f).
				Build()).
			Build())
		if err != nil {
			return fmt.Errorf("feishu upload file: %w", err)
		}
		if !upResp.Success() || upResp.Data == nil || upResp.Data.FileKey == nil {
			return fmt.Errorf("feishu upload file code=%d msg=%s", upResp.Code, upResp.Msg)
		}
		contentBytes, _ := json.Marshal(map[string]string{"file_key": *upResp.Data.FileKey})
		msgResp, err := a.apiClient.Im.Message.Create(ctx, larkim.NewCreateMessageReqBuilder().
			ReceiveIdType("chat_id").
			Body(larkim.NewCreateMessageReqBodyBuilder().
				ReceiveId(chatID).
				MsgType("file").
				Content(string(contentBytes)).
				Build()).
			Build())
		if err != nil {
			return err
		}
		if !msgResp.Success() {
			return fmt.Errorf("feishu send file code=%d msg=%s", msgResp.Code, msgResp.Msg)
		}
	}

	if strings.TrimSpace(caption) != "" {
		_, _ = a.sendTextOrCard(ctx, chatID, caption)
	}
	return nil
}

func (a *Adapter) handleEventSafe(ctx context.Context, event *larkim.P2MessageReceiveV1) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[feishu] panic recovered: %v", r)
		}
	}()
	a.handleEvent(ctx, event)
}

func (a *Adapter) handleEvent(ctx context.Context, event *larkim.P2MessageReceiveV1) {
	if event == nil || event.Event == nil || event.Event.Message == nil {
		return
	}
	msg := event.Event.Message
	msgID := deref(msg.MessageId)
	chatID := deref(msg.ChatId)
	chatType := deref(msg.ChatType)
	msgType := deref(msg.MessageType)
	rawContent := deref(msg.Content)

	if chatID == "" || (msgID != "" && a.isDuplicate(msgID)) {
		return
	}

	senderOpenID := ""
	if event.Event.Sender != nil && event.Event.Sender.SenderId != nil {
		senderOpenID = deref(event.Event.Sender.SenderId.OpenId)
	}
	if len(a.allowSet) > 0 && senderOpenID != "" && !a.allowSet[senderOpenID] {
		log.Printf("[feishu] blocked unauthorized sender=%s", safePrefix(senderOpenID, 10))
		return
	}

	if chatType == "group" && a.cfg.ShouldRequireMention() && len(msg.Mentions) == 0 {
		return
	}

	text := extractFeishuText(msgType, rawContent)
	mediaNote, imgPaths := a.downloadFeishuMedia(ctx, msgID, msgType, rawContent)
	if text == "" && mediaNote == "" && len(imgPaths) == 0 {
		return
	}

	log.Printf("[feishu] inbound chat=%s type=%s len=%d imgs=%d", safePrefix(chatID, 10), chatType, len(text), len(imgPaths))

	var placeholderID string
	if a.cfg.ShouldUseCard() {
		if id, err := a.sendCard(ctx, chatID, "思考中..."); err == nil {
			placeholderID = id
		}
	}

	var progMu sync.Mutex
	var curPlan *session.PlanState
	var commentaries []string
	var curTool string
	var lastPatchAt time.Time
	reply, err := a.ag.HandleMessage(ctx, agent.IncomingMessage{
		Channel:    "feishu",
		ChatID:     chatID,
		UserID:     senderOpenID,
		Text:       text,
		MediaInfo:  mediaNote,
		ImagePaths: imgPaths,
		OnProgressEvent: func(ev agent.ProgressEvent) {
			progMu.Lock()
			immediate := false
			switch ev.Kind {
			case "plan":
				if ev.Plan != nil {
					curPlan = agent.ClonePlan(ev.Plan)
					immediate = true
				}
			case "commentary":
				c := strings.TrimSpace(ev.Commentary)
				if c != "" && (len(commentaries) == 0 || commentaries[len(commentaries)-1] != c) {
					commentaries = append(commentaries, c)
					if len(commentaries) > 5 {
						commentaries = commentaries[len(commentaries)-5:]
					}
					immediate = true
				}
			case "tool":
				if ev.ToolLine != "" {
					curTool = ev.ToolLine
				}
			}
			now := time.Now()
			shouldPatch := placeholderID != "" && (immediate || lastPatchAt.IsZero() || now.Sub(lastPatchAt) >= 700*time.Millisecond)
			var cardMD string
			if shouldPatch {
				lastPatchAt = now
				var sb strings.Builder
				switch {
				case curPlan != nil:
					sb.WriteString(agent.FormatPlanText(*curPlan))
					if curTool != "" {
						sb.WriteString("\n\n" + curTool)
					}
				case len(commentaries) > 0:
					sb.WriteString("**处理中...**\n\n")
					for _, c := range commentaries {
						sb.WriteString("💬 " + c + "\n")
					}
					if curTool != "" {
						sb.WriteString("\n" + curTool)
					}
				default:
					sb.WriteString("处理中...\n\n" + curTool)
				}
				cardMD = strings.TrimSpace(sb.String())
			}
			progMu.Unlock()
			if shouldPatch && cardMD != "" {
				_ = a.patchCard(ctx, placeholderID, cardMD)
			}
		},
	})
	if err != nil {
		reply = fmt.Sprintf("处理失败：%v", err)
	}
	if err == nil && strings.TrimSpace(reply) == "" {
		if placeholderID != "" {
			_ = a.patchCard(ctx, placeholderID, "↪ 已合并到当前处理中…")
		}
		return
	}
	if strings.TrimSpace(reply) == "" {
		reply = "（无输出）"
	}

	progMu.Lock()
	planSnap := agent.ClonePlan(curPlan)
	commSnap := append([]string(nil), commentaries...)
	progMu.Unlock()
	if planSnap != nil {
		agent.AutoCompleteFinalStep(planSnap)
		reply = agent.FormatPlanTextNoNote(*planSnap) + "\n\n---\n\n" + reply
	} else if len(commSnap) >= 2 {
		var hdr strings.Builder
		hdr.WriteString("> **执行进展**\n")
		for _, c := range commSnap {
			hdr.WriteString("> · " + c + "\n")
		}
		reply = hdr.String() + "\n---\n\n" + reply
	}

	if placeholderID != "" {
		if len(reply) <= 24000 {
			if err := a.patchCard(ctx, placeholderID, reply); err == nil {
				return
			}
		} else {
			chunks := splitUTF8Chunks(reply, 20000)
			if len(chunks) > 0 {
				if err := a.patchCard(ctx, placeholderID, chunks[0]); err != nil {
					log.Printf("[feishu] patchCard chunk 1 failed: %v", err)
				}
				for i, ch := range chunks[1:] {
					if _, err := a.sendText(ctx, chatID, ch); err != nil {
						log.Printf("[feishu] sendText chunk %d failed: %v", i+2, err)
					}
				}
			}
			return
		}
	}

	if _, err := a.sendTextOrCard(ctx, chatID, reply); err != nil {
		log.Printf("[feishu] send failed: %v", err)
	}
}

func (a *Adapter) sendTextOrCard(ctx context.Context, chatID, text string) (string, error) {
	if a.cfg.ShouldUseCard() && len(text) <= 24000 {
		if id, err := a.sendCard(ctx, chatID, text); err == nil {
			return id, nil
		}
	}
	return a.sendText(ctx, chatID, text)
}

func (a *Adapter) sendText(ctx context.Context, chatID, text string) (string, error) {
	bodyBytes, _ := json.Marshal(map[string]string{"text": text})
	resp, err := a.apiClient.Im.Message.Create(ctx, larkim.NewCreateMessageReqBuilder().
		ReceiveIdType("chat_id").
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(chatID).
			MsgType("text").
			Content(string(bodyBytes)).
			Build()).
		Build())
	if err != nil {
		return "", err
	}
	if !resp.Success() {
		return "", fmt.Errorf("feishu sendText code=%d msg=%s", resp.Code, resp.Msg)
	}
	if resp.Data != nil && resp.Data.MessageId != nil {
		return *resp.Data.MessageId, nil
	}
	return "", nil
}

func buildMarkdownCard(md string) string {
	return format.BuildFeishuCard2(md)
}

func (a *Adapter) sendCard(ctx context.Context, chatID, md string) (string, error) {
	resp, err := a.apiClient.Im.Message.Create(ctx, larkim.NewCreateMessageReqBuilder().
		ReceiveIdType("chat_id").
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(chatID).
			MsgType("interactive").
			Content(buildMarkdownCard(md)).
			Build()).
		Build())
	if err != nil {
		return "", err
	}
	if !resp.Success() {
		return "", fmt.Errorf("feishu sendCard code=%d msg=%s", resp.Code, resp.Msg)
	}
	if resp.Data != nil && resp.Data.MessageId != nil {
		return *resp.Data.MessageId, nil
	}
	return "", nil
}

func (a *Adapter) patchCard(ctx context.Context, messageID, md string) error {
	resp, err := a.apiClient.Im.Message.Patch(ctx, larkim.NewPatchMessageReqBuilder().
		MessageId(messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().
			Content(buildMarkdownCard(md)).
			Build()).
		Build())
	if err != nil {
		return err
	}
	if !resp.Success() {
		return fmt.Errorf("feishu patchCard code=%d msg=%s", resp.Code, resp.Msg)
	}
	return nil
}

func (a *Adapter) isDuplicate(msgID string) bool {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, exp := range a.dedup {
		if now.After(exp) {
			delete(a.dedup, k)
		}
	}
	if _, ok := a.dedup[msgID]; ok {
		return true
	}
	a.dedup[msgID] = now.Add(5 * time.Minute)
	return false
}

var mentionRe = regexp.MustCompile(`@_user_\d+\s*`)

func extractPostImageKeys(rawContent string, maxImages int) []string {
	if maxImages <= 0 {
		maxImages = 4
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawContent), &parsed); err != nil {
		return nil
	}
	rows, ok := parsed["content"].([]any)
	if !ok {
		return nil
	}
	var keys []string
	for _, row := range rows {
		cols, ok := row.([]any)
		if !ok {
			continue
		}
		for _, cell := range cols {
			cm, ok := cell.(map[string]any)
			if !ok {
				continue
			}
			if tag, _ := cm["tag"].(string); tag == "img" {
				if ik, _ := cm["image_key"].(string); strings.TrimSpace(ik) != "" {
					keys = append(keys, strings.TrimSpace(ik))
					if len(keys) >= maxImages {
						return keys
					}
				}
			}
		}
	}
	return keys
}

func splitUTF8Chunks(s string, maxBytes int) []string {
	if s == "" {
		return nil
	}
	if maxBytes <= 0 || len(s) <= maxBytes {
		return []string{s}
	}
	var chunks []string
	rest := s
	for len(rest) > 0 {
		if len(rest) <= maxBytes {
			chunks = append(chunks, rest)
			break
		}
		cut := maxBytes
		// Prefer splitting on a newline in the second half of the window.
		if nl := strings.LastIndexByte(rest[:cut], '\n'); nl >= maxBytes/2 {
			cut = nl + 1
		} else {
			for cut > 0 && (rest[cut]&0xC0) == 0x80 {
				cut--
			}
			if cut == 0 {
				cut = len(rest)
			}
		}
		chunks = append(chunks, rest[:cut])
		rest = rest[cut:]
	}
	return chunks
}

func (a *Adapter) downloadFeishuMedia(ctx context.Context, msgID, msgType, rawContent string) (string, []string) {
	if msgID == "" || (msgType != "image" && msgType != "file" && msgType != "post") {
		return "", nil
	}
	if msgType == "post" {
		keys := extractPostImageKeys(rawContent, 4)
		if len(keys) == 0 {
			return "", nil
		}
		homeDir, _ := os.UserHomeDir()
		cacheDir := filepath.Join(homeDir, ".pigo", "cache", "feishu")
		_ = os.MkdirAll(cacheDir, 0o755)
		var notes, imgs []string
		for _, fk := range keys {
			resp, err := a.apiClient.Im.MessageResource.Get(ctx, larkim.NewGetMessageResourceReqBuilder().
				MessageId(msgID).
				FileKey(fk).
				Type("image").
				Build())
			if err != nil || !resp.Success() {
				continue
			}
			outPath := filepath.Join(cacheDir, fmt.Sprintf("fs_%d.png", time.Now().UnixNano()))
			if err := resp.WriteFile(outPath); err != nil {
				continue
			}
			var size int64
			if st, err := os.Stat(outPath); err == nil {
				size = st.Size()
			}
			notes = append(notes, fmt.Sprintf("[用户发送了图片，已保存到 %s (%d bytes)]", outPath, size))
			imgs = append(imgs, outPath)
		}
		return strings.Join(notes, "\n"), imgs
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawContent), &parsed); err != nil {
		return "", nil
	}
	var fileKey, resType, ext string
	switch msgType {
	case "image":
		fileKey, _ = parsed["image_key"].(string)
		resType, ext = "image", ".png"
	case "file":
		fileKey, _ = parsed["file_key"].(string)
		resType, ext = "file", ".bin"
		if fn, _ := parsed["file_name"].(string); fn != "" {
			ext = "_" + filepath.Base(fn)
		}
	}
	if fileKey == "" {
		return "", nil
	}
	resp, err := a.apiClient.Im.MessageResource.Get(ctx, larkim.NewGetMessageResourceReqBuilder().
		MessageId(msgID).
		FileKey(fileKey).
		Type(resType).
		Build())
	if err != nil || !resp.Success() {
		log.Printf("[feishu] download %s failed: err=%v code=%d", msgType, err, func() int {
			if resp != nil {
				return resp.Code
			}
			return -1
		}())
		return "", nil
	}
	homeDir, _ := os.UserHomeDir()
	cacheDir := filepath.Join(homeDir, ".pigo", "cache", "feishu")
	_ = os.MkdirAll(cacheDir, 0o755)
	outPath := filepath.Join(cacheDir, fmt.Sprintf("fs_%d%s", time.Now().UnixNano(), ext))
	if err := resp.WriteFile(outPath); err != nil {
		log.Printf("[feishu] save %s failed: %v", msgType, err)
		return "", nil
	}
	var size int64
	if st, err := os.Stat(outPath); err == nil {
		size = st.Size()
	}
	note := fmt.Sprintf("[用户发送了%s，已保存到 %s (%d bytes)]", map[string]string{"image": "图片", "file": "文件"}[msgType], outPath, size)
	var imgs []string
	if msgType == "image" {
		imgs = []string{outPath}
	}
	return note, imgs
}

func extractFeishuText(msgType, rawContent string) string {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawContent), &parsed); err != nil {
		return strings.TrimSpace(rawContent)
	}
	var txt string
	switch msgType {
	case "text":
		txt, _ = parsed["text"].(string)
	case "post":
		// Flatten post paragraphs
		var sb strings.Builder
		if title, _ := parsed["title"].(string); title != "" {
			sb.WriteString(title + "\n")
		}
		if content, ok := parsed["content"].([]any); ok {
			for _, row := range content {
				if cols, ok := row.([]any); ok {
					for _, cell := range cols {
						if cm, ok := cell.(map[string]any); ok {
							if t, _ := cm["text"].(string); t != "" {
								sb.WriteString(t)
							}
						}
					}
					sb.WriteByte('\n')
				}
			}
		}
		txt = sb.String()
	default:
		return ""
	}
	txt = mentionRe.ReplaceAllString(txt, "")
	return strings.TrimSpace(txt)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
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

// SenderOpenIDFallback is a helper method shim if needed; kept local via extension below.
type senderShim interface{}
