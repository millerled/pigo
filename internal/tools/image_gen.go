package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/millerled/pigo/internal/config"
	"github.com/millerled/pigo/internal/llm"
)

// GenerateImageTool calls an OpenAI-compatible /images/generations endpoint and saves the PNG locally.
type GenerateImageTool struct {
	Cfg     *config.Config
	HomeDir string
}

func (t *GenerateImageTool) Name() string { return "generate_image" }
func (t *GenerateImageTool) Description() string {
	return "Generate an image from a text prompt using the configured image model and save it locally; pair with send_media to send it to WeChat/Feishu/Desktop."
}
func (t *GenerateImageTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"prompt": map[string]any{"type": "string", "description": "Detailed image generation prompt"},
			"model":  map[string]any{"type": "string", "description": "Optional image model (default antigravity/gemini-3.1-flash-image)"},
			"size":   map[string]any{"type": "string", "description": "Optional size like 1024x1024"},
		},
		"required": []string{"prompt"},
	}
}

func (t *GenerateImageTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Prompt string `json:"prompt"`
		Model  string `json:"model"`
		Size   string `json:"size"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if strings.TrimSpace(args.Prompt) == "" {
		return "", fmt.Errorf("prompt must not be empty")
	}
	if strings.TrimSpace(args.Model) == "" {
		args.Model = "antigravity/gemini-3.1-flash-image"
	}
	if strings.TrimSpace(args.Size) == "" {
		args.Size = "1024x1024"
	}

	_, prov, modelName, err := t.Cfg.ResolveProvider(args.Model)
	if err != nil {
		return "", err
	}

	httpCli := llm.NewHTTPClient(prov.Proxy, 90*time.Second)
	payload, _ := json.Marshal(map[string]any{
		"model":           modelName,
		"prompt":          args.Prompt,
		"size":            args.Size,
		"n":               1,
		"response_format": "b64_json",
	})
	endpoint := strings.TrimRight(prov.BaseURL, "/") + "/images/generations"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if prov.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+prov.APIKey)
	}

	resp, err := httpCli.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 25*1024*1024))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("image API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		Data []struct {
			B64JSON string `json:"b64_json"`
			URL     string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Data) == 0 {
		return "", fmt.Errorf("unexpected image API response: %s", strings.TrimSpace(string(body)))
	}

	var imgBytes []byte
	if parsed.Data[0].B64JSON != "" {
		imgBytes, err = base64.StdEncoding.DecodeString(parsed.Data[0].B64JSON)
		if err != nil {
			return "", err
		}
	} else if parsed.Data[0].URL != "" {
		dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.Data[0].URL, nil)
		if err != nil {
			return "", err
		}
		dlResp, err := httpCli.Do(dlReq)
		if err != nil {
			return "", err
		}
		imgBytes, err = io.ReadAll(io.LimitReader(dlResp.Body, 25*1024*1024))
		dlResp.Body.Close()
		if err != nil {
			return "", err
		}
	} else {
		return "", fmt.Errorf("image API returned neither b64_json nor url")
	}

	mediaDir := filepath.Join(t.HomeDir, "media")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		return "", err
	}
	outPath := filepath.Join(mediaDir, fmt.Sprintf("img_%d.png", time.Now().UnixNano()))
	if err := os.WriteFile(outPath, imgBytes, 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("Generated image saved to: %s (%d bytes). Call send_media(path=%q) to send it to the user.", outPath, len(imgBytes), outPath), nil
}
