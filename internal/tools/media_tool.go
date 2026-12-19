package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

type replyTargetKey struct{}

// ReplyTarget identifies the active channel and chat_id for the current turn.
type ReplyTarget struct {
	Channel string
	ChatID  string
}

func WithReplyTarget(ctx context.Context, channel, chatID string) context.Context {
	return context.WithValue(ctx, replyTargetKey{}, ReplyTarget{Channel: channel, ChatID: chatID})
}

func ReplyTargetFromContext(ctx context.Context) ReplyTarget {
	if v, ok := ctx.Value(replyTargetKey{}).(ReplyTarget); ok {
		return v
	}
	return ReplyTarget{}
}

// MediaRouter delivers an image/file to the requested channel and/or desktop timeline.
type MediaRouter interface {
	SendMedia(ctx context.Context, channel, chatID, filePath, caption string) (string, error)
}

type SendMediaTool struct {
	Cwd    string
	Router MediaRouter
}

func (t *SendMediaTool) Name() string { return "send_media" }
func (t *SendMediaTool) Description() string {
	return "Send a local image or file directly to the user in WeChat, Feishu, or Desktop console."
}
func (t *SendMediaTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":    map[string]any{"type": "string", "description": "Local image or file path"},
			"caption": map[string]any{"type": "string", "description": "Optional text caption"},
			"channel": map[string]any{"type": "string", "description": "Optional target channel: weixin, feishu, or webui (defaults to current turn channel)"},
			"chat_id": map[string]any{"type": "string", "description": "Optional target chat/user ID"},
		},
		"required": []string{"path"},
	}
}

func (t *SendMediaTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	if t.Router == nil {
		return "", fmt.Errorf("media delivery is not available in this mode")
	}
	var args struct {
		Path    string `json:"path"`
		Caption string `json:"caption"`
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	full := absPath(t.Cwd, args.Path)
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		return "", fmt.Errorf("file not found: %s", full)
	}

	tgt := ReplyTargetFromContext(ctx)
	ch := strings.TrimSpace(args.Channel)
	if ch == "" {
		ch = tgt.Channel
	}
	if ch == "" {
		ch = "webui"
	}
	chatID := strings.TrimSpace(args.ChatID)
	if chatID == "" && ch == tgt.Channel {
		chatID = tgt.ChatID
	}

	return t.Router.SendMedia(ctx, ch, chatID, full, strings.TrimSpace(args.Caption))
}
