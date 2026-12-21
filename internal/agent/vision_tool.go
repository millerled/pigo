package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/millerled/pigo/internal/llm"
	"github.com/millerled/pigo/internal/session"
	"github.com/millerled/pigo/internal/tools"
)

// InspectImageTool lets the active multimodal model (e.g. DeepSeek V4.1 Flash)
// analyze local images, screenshots, or browser captures directly.
type InspectImageTool struct {
	ag *Agent
}

func (t *InspectImageTool) Name() string { return "inspect_image" }

func (t *InspectImageTool) Description() string {
	return "Inspect 1-4 local image files (PNG/JPG/WEBP/GIF/BMP) directly using the active model's native vision capability. Use this for local images, screenshots, or captures saved by browser(action=\"screenshot\")."
}

func (t *InspectImageTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "Path to a single local image file",
			},
			"paths": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Paths to 1-4 local image files to inspect together",
			},
			"prompt": map[string]any{
				"type":        "string",
				"description": "Specific question or analysis instruction for the image(s)",
			},
		},
	}
}

func (t *InspectImageTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path   string   `json:"path"`
		Paths  []string `json:"paths"`
		Prompt string   `json:"prompt"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}

	rawPaths := make([]string, 0, 1+len(args.Paths))
	if p := strings.TrimSpace(args.Path); p != "" {
		rawPaths = append(rawPaths, p)
	}
	for _, p := range args.Paths {
		if p = strings.TrimSpace(p); p != "" {
			rawPaths = append(rawPaths, p)
		}
	}
	if len(rawPaths) == 0 {
		return "", fmt.Errorf("path or paths must contain at least one image path")
	}

	t.ag.mu.RLock()
	cwd := t.ag.cfg.Tools.Cwd
	tgt := tools.ReplyTargetFromContext(ctx)
	chatKey := t.ag.ChatKey(tgt.Channel, tgt.ChatID)
	modelOverride := t.ag.store.ModelOverride(chatKey)
	pName, prov, modelName, err := t.ag.cfg.ResolveProvider(modelOverride)
	t.ag.mu.RUnlock()
	if err != nil {
		return "", err
	}

	const maxImages = 4
	const maxImageBytes = 8 * 1024 * 1024
	const maxTotalBytes = 16 * 1024 * 1024

	seen := make(map[string]bool)
	var validPaths []string
	var skipped []string
	var totalBytes int64
	for _, rp := range rawPaths {
		if len(validPaths) >= maxImages {
			break
		}
		abs := rp
		if !filepath.IsAbs(abs) && cwd != "" {
			abs = filepath.Join(cwd, abs)
		}
		if cleaned, err := filepath.Abs(abs); err == nil {
			abs = cleaned
		}
		key := strings.ToLower(abs)
		if seen[key] {
			continue
		}
		seen[key] = true

		if imageMIMEFromPath(abs) == "" {
			skipped = append(skipped, fmt.Sprintf("%s (不支持的图片格式)", filepath.Base(abs)))
			continue
		}
		info, err := os.Stat(abs)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("%s (%v)", filepath.Base(abs), err))
			continue
		}
		if info.IsDir() || info.Size() == 0 {
			skipped = append(skipped, fmt.Sprintf("%s (空文件或目录)", filepath.Base(abs)))
			continue
		}
		if info.Size() > maxImageBytes {
			skipped = append(skipped, fmt.Sprintf("%s (超过单图 8 MiB 上限)", filepath.Base(abs)))
			continue
		}
		if totalBytes+info.Size() > maxTotalBytes {
			skipped = append(skipped, fmt.Sprintf("%s (超过单轮总计 16 MiB 上限)", filepath.Base(abs)))
			continue
		}
		totalBytes += info.Size()
		validPaths = append(validPaths, abs)
	}

	if len(validPaths) == 0 {
		return "", fmt.Errorf("no valid image files to inspect: %s", strings.Join(skipped, "; "))
	}

	prompt := strings.TrimSpace(args.Prompt)
	if prompt == "" {
		prompt = "请仔细查看图片，准确识别其中的文字、界面元素、数据或核心信息并清晰作答。"
	}

	userMsg := session.Message{
		Role:       "user",
		Content:    prompt,
		ImagePaths: validPaths,
	}
	wireMsgs := []llm.WireMessage{
		{
			Role:    "system",
			Content: "你是高精度视觉分析助手，请忠实基于图片内容回答，绝不编造看不清的文字或细节。",
		},
		{
			Role:    "user",
			Content: buildWireContent(userMsg, true),
		},
	}

	resp, err := llm.NewClient(prov).Chat(ctx, llm.ChatRequest{
		Model:    modelName,
		Messages: wireMsgs,
		Tools:    nil,
	})
	if err != nil {
		return "", err
	}
	ch := tgt.Channel
	if ch == "" {
		ch = "vision"
	}
	t.ag.recordUsage(ch, pName, modelName, resp.Usage, []session.Message{userMsg}, resp.Content)

	out := strings.TrimSpace(resp.Content)
	if out == "" {
		return "", fmt.Errorf("vision model returned empty response")
	}
	if len(skipped) > 0 {
		out += "\n\n（已跳过：" + strings.Join(skipped, "；") + "）"
	}
	return out, nil
}
