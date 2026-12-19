package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/millerled/pigo/internal/config"
	"github.com/millerled/pigo/internal/session"
)

// ToolDefinition describes a tool in OpenAI function-calling schema.
type ToolDefinition struct {
	Type     string             `json:"type"`
	Function FunctionDefinition `json:"function"`
}

type FunctionDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type Usage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CacheReadTokens     int `json:"cache_read_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
}

type ChatResponse struct {
	Content          string
	ReasoningContent string
	ToolCalls        []session.ToolCall
	FinishReason     string
	Usage            Usage
}

type ChatRequest struct {
	Model       string
	Messages    []WireMessage
	Tools       []ToolDefinition
	Temperature *float64
	Stream      bool
	OnDelta     func(textDelta string)
}

type WireMessage struct {
	Role       string             `json:"role"`
	Content    any                `json:"content,omitempty"`
	ToolCalls  []session.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string             `json:"tool_call_id,omitempty"`
	Name       string             `json:"name,omitempty"`
}

// Client calls an OpenAI-compatible /chat/completions endpoint.
type Client struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
}

func NewClient(prov config.Provider) *Client {
	timeout := time.Duration(prov.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &Client{
		baseURL:    strings.TrimRight(prov.BaseURL, "/"),
		apiKey:     prov.APIKey,
		httpClient: NewHTTPClient(prov.Proxy, timeout),
	}
}

func (c *Client) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	payload := map[string]any{
		"model":    req.Model,
		"messages": req.Messages,
	}
	if len(req.Tools) > 0 {
		payload["tools"] = req.Tools
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.Stream {
		payload["stream"] = true
		payload["stream_options"] = map[string]any{"include_usage": true}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	endpoint := c.baseURL + "/chat/completions"
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * time.Second):
			}
		}

		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if c.apiKey != "" {
			httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
		}

		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			return nil, fmt.Errorf("LLM API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}

		if req.Stream && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
			out, err := parseSSE(resp.Body, req.OnDelta)
			resp.Body.Close()
			return out, err
		}

		out, err := parseJSONResponse(resp.Body)
		resp.Body.Close()
		if err == nil && req.OnDelta != nil && out.Content != "" {
			req.OnDelta(out.Content)
		}
		return out, err
	}
	return nil, fmt.Errorf("LLM request failed after retries: %w", lastErr)
}

func parseJSONResponse(r io.Reader) (*ChatResponse, error) {
	var parsed struct {
		Choices []struct {
			Message struct {
				Content          string             `json:"content"`
				ReasoningContent string             `json:"reasoning_content"`
				Reasoning        string             `json:"reasoning"`
				ToolCalls        []session.ToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage Usage `json:"usage"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(r).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("decode LLM response: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return nil, fmt.Errorf("LLM error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("LLM returned 0 choices")
	}
	ch := parsed.Choices[0]
	for i := range ch.Message.ToolCalls {
		if ch.Message.ToolCalls[i].Type == "" {
			ch.Message.ToolCalls[i].Type = "function"
		}
	}
	usage := parsed.Usage
	if usage.CacheReadTokens == 0 && usage.PromptTokensDetails != nil {
		usage.CacheReadTokens = usage.PromptTokensDetails.CachedTokens
	}
	reason := ch.Message.ReasoningContent
	if reason == "" {
		reason = ch.Message.Reasoning
	}
	return &ChatResponse{
		Content:          ch.Message.Content,
		ReasoningContent: reason,
		ToolCalls:        ch.Message.ToolCalls,
		FinishReason:     ch.FinishReason,
		Usage:            usage,
	}, nil
}

func parseSSE(r io.Reader, onDelta func(string)) (*ChatResponse, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var contentBuf strings.Builder
	var reasonBuf strings.Builder
	var finishReason string
	var usage Usage
	tcMap := make(map[int]*session.ToolCall)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *Usage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if chunk.Usage != nil {
			usage = *chunk.Usage
			if usage.CacheReadTokens == 0 && usage.PromptTokensDetails != nil {
				usage.CacheReadTokens = usage.PromptTokensDetails.CachedTokens
			}
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		ch := chunk.Choices[0]
		if ch.FinishReason != "" {
			finishReason = ch.FinishReason
		}
		if ch.Delta.Content != "" {
			contentBuf.WriteString(ch.Delta.Content)
			if onDelta != nil {
				onDelta(ch.Delta.Content)
			}
		}
		if ch.Delta.ReasoningContent != "" {
			reasonBuf.WriteString(ch.Delta.ReasoningContent)
		} else if ch.Delta.Reasoning != "" {
			reasonBuf.WriteString(ch.Delta.Reasoning)
		}
		for _, tc := range ch.Delta.ToolCalls {
			cur, ok := tcMap[tc.Index]
			if !ok {
				cur = &session.ToolCall{Type: "function"}
				tcMap[tc.Index] = cur
			}
			if tc.ID != "" {
				cur.ID = tc.ID
			}
			if tc.Type != "" {
				cur.Type = tc.Type
			}
			if tc.Function.Name != "" {
				cur.Function.Name += tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				cur.Function.Arguments += tc.Function.Arguments
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	indices := make([]int, 0, len(tcMap))
	for k := range tcMap {
		indices = append(indices, k)
	}
	sort.Ints(indices)
	toolCalls := make([]session.ToolCall, 0, len(indices))
	for _, idx := range indices {
		toolCalls = append(toolCalls, *tcMap[idx])
	}

	return &ChatResponse{
		Content:          contentBuf.String(),
		ReasoningContent: reasonBuf.String(),
		ToolCalls:        toolCalls,
		FinishReason:     finishReason,
		Usage:            usage,
	}, nil
}
