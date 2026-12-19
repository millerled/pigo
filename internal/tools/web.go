package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/millerled/pigo/internal/llm"
)

// DetectLocalProxy returns an active local HTTP proxy URL from env vars or
// Clash Verge's default port (127.0.0.1:7897) if reachable.
func DetectLocalProxy() string {
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	conn, err := net.DialTimeout("tcp", "127.0.0.1:7897", 250*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return "http://127.0.0.1:7897"
	}
	return ""
}

func doHTTPWithProxyMode(ctx context.Context, buildReq func() (*http.Request, error), proxyMode string, timeout time.Duration) (*http.Response, string, error) {
	mode := strings.ToLower(strings.TrimSpace(proxyMode))
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "direct", "none":
		req, err := buildReq()
		if err != nil {
			return nil, "direct", err
		}
		resp, err := llm.NewHTTPClient("direct", timeout).Do(req)
		return resp, "direct", err

	case "proxy":
		px := DetectLocalProxy()
		if px == "" {
			return nil, "proxy", fmt.Errorf("no local proxy detected (env proxy empty and 127.0.0.1:7897 not listening)")
		}
		req, err := buildReq()
		if err != nil {
			return nil, "proxy", err
		}
		resp, err := llm.NewHTTPClient(px, timeout).Do(req)
		return resp, "proxy(" + px + ")", err

	default: // "auto"
		req, err := buildReq()
		if err != nil {
			return nil, "direct", err
		}
		directTimeout := timeout
		if directTimeout > 8*time.Second {
			directTimeout = 8 * time.Second
		}
		resp, err := llm.NewHTTPClient("direct", directTimeout).Do(req)
		if err == nil {
			return resp, "direct", nil
		}
		if ctx.Err() != nil {
			return nil, "direct", ctx.Err()
		}
		px := DetectLocalProxy()
		if px == "" {
			return nil, "direct", err
		}
		req2, err2 := buildReq()
		if err2 != nil {
			return nil, "proxy", err2
		}
		resp2, err2 := llm.NewHTTPClient(px, timeout).Do(req2)
		if err2 != nil {
			return nil, "proxy(" + px + ")", fmt.Errorf("direct failed (%v); proxy %s failed (%w)", err, px, err2)
		}
		return resp2, "proxy(" + px + ")", nil
	}
}

// NetworkProxyTool lets the model inspect local proxy state, compare direct vs proxy reachability,
// and explicitly fetch URLs through the chosen route.
type NetworkProxyTool struct{}

func NewNetworkProxyTool() *NetworkProxyTool { return &NetworkProxyTool{} }

func (t *NetworkProxyTool) Name() string { return "network_proxy" }
func (t *NetworkProxyTool) Description() string {
	return "Check local proxy availability (e.g. Clash 127.0.0.1:7897), probe direct vs proxy reachability for a URL, or fetch a URL with explicit proxy mode (auto/direct/proxy)."
}
func (t *NetworkProxyTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":    map[string]any{"type": "string", "enum": []string{"status", "probe", "fetch"}, "description": "Action to perform"},
			"url":       map[string]any{"type": "string", "description": "Target URL (required for probe/fetch)"},
			"proxy":     map[string]any{"type": "string", "enum": []string{"auto", "direct", "proxy"}, "description": "Proxy mode for fetch (default auto)"},
			"max_chars": map[string]any{"type": "integer", "description": "Max returned chars for fetch (default 15000)"},
		},
		"required": []string{"action"},
	}
}

func (t *NetworkProxyTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Action   string `json:"action"`
		URL      string `json:"url"`
		Proxy    string `json:"proxy"`
		MaxChars int    `json:"max_chars"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "status":
		px := DetectLocalProxy()
		if px == "" {
			return "本地代理状态：未检测到可用代理（环境变量为空，且 127.0.0.1:7897 未监听）。", nil
		}
		return fmt.Sprintf("本地代理状态：在线 (%s)。可用 web_fetch/web_search(proxy=\"auto\"|\"proxy\")、network_proxy(action=\"fetch\") 或 run_command(use_proxy=true)。", px), nil

	case "probe":
		target := strings.TrimSpace(args.URL)
		if target == "" {
			return "", fmt.Errorf("url is required for action=probe")
		}
		probeOnce := func(mode string) string {
			t0 := time.Now()
			resp, route, err := doHTTPWithProxyMode(ctx, func() (*http.Request, error) {
				req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
				if err != nil {
					return nil, err
				}
				req.Header.Set("User-Agent", "pigo/1.0")
				return req, nil
			}, mode, 6*time.Second)
			ms := time.Since(t0).Milliseconds()
			if err != nil {
				return fmt.Sprintf("- %s: FAIL (%dms) — %v", route, ms, err)
			}
			_ = resp.Body.Close()
			return fmt.Sprintf("- %s: HTTP %d (%dms)", route, resp.StatusCode, ms)
		}
		var sb strings.Builder
		sb.WriteString("可达性对比：" + target + "\n")
		sb.WriteString(probeOnce("direct") + "\n")
		if DetectLocalProxy() != "" {
			sb.WriteString(probeOnce("proxy"))
		} else {
			sb.WriteString("- proxy: 未检测到本地代理")
		}
		return sb.String(), nil

	case "fetch":
		target := strings.TrimSpace(args.URL)
		if target == "" {
			return "", fmt.Errorf("url is required for action=fetch")
		}
		if args.MaxChars <= 0 {
			args.MaxChars = 15000
		}
		resp, route, err := doHTTPWithProxyMode(ctx, func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("User-Agent", "pigo/1.0")
			return req, nil
		}, args.Proxy, 25*time.Second)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		if err != nil {
			return "", err
		}
		if resp.StatusCode >= 400 {
			return "", fmt.Errorf("HTTP %d from %s (via %s)", resp.StatusCode, target, route)
		}
		text := stripHTML(string(body))
		if len(text) > args.MaxChars {
			text = text[:args.MaxChars] + "\n... [truncated]"
		}
		return fmt.Sprintf("[via %s]\n%s", route, text), nil

	default:
		return "", fmt.Errorf("unknown action %q (expected status, probe, or fetch)", args.Action)
	}
}

// WebFetchTool fetches a URL and extracts readable plain text.
type WebFetchTool struct {
	Client *http.Client
}

func NewWebFetchTool() *WebFetchTool {
	return &WebFetchTool{}
}

func (t *WebFetchTool) Name() string        { return "web_fetch" }
func (t *WebFetchTool) Description() string { return "Fetch a web page URL and return its readable text content. Supports proxy='auto' (default, tries direct then local proxy), 'direct', or 'proxy'." }
func (t *WebFetchTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url":       map[string]any{"type": "string"},
			"max_chars": map[string]any{"type": "integer", "description": "Default 15000"},
			"proxy":     map[string]any{"type": "string", "enum": []string{"auto", "direct", "proxy"}, "description": "Default auto"},
		},
		"required": []string{"url"},
	}
}

func (t *WebFetchTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		URL      string `json:"url"`
		MaxChars int    `json:"max_chars"`
		Proxy    string `json:"proxy"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if args.MaxChars <= 0 {
		args.MaxChars = 15000
	}
	buildReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, args.URL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "pigo/1.0")
		return req, nil
	}
	var resp *http.Response
	var err error
	if t.Client != nil {
		req, rerr := buildReq()
		if rerr != nil {
			return "", rerr
		}
		resp, err = t.Client.Do(req)
	} else {
		resp, _, err = doHTTPWithProxyMode(ctx, buildReq, args.Proxy, 25*time.Second)
	}
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, args.URL)
	}
	text := stripHTML(string(body))
	if len(text) > args.MaxChars {
		text = text[:args.MaxChars] + "\n... [truncated]"
	}
	return text, nil
}

// WebSearchTool searches the web using Tavily, Brave, or DuckDuckGo Lite fallback.
type WebSearchTool struct {
	TavilyKey string
	BraveKey  string
	Client    *http.Client
}

func NewWebSearchTool(tavilyKey, braveKey string) *WebSearchTool {
	return &WebSearchTool{
		TavilyKey: strings.TrimSpace(tavilyKey),
		BraveKey:  strings.TrimSpace(braveKey),
	}
}

func (t *WebSearchTool) Name() string        { return "web_search" }
func (t *WebSearchTool) Description() string { return "Search the web for recent information. Supports proxy='auto' (default, tries direct then local proxy), 'direct', or 'proxy'." }
func (t *WebSearchTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":       map[string]any{"type": "string"},
			"max_results": map[string]any{"type": "integer", "description": "Default 5"},
			"proxy":       map[string]any{"type": "string", "enum": []string{"auto", "direct", "proxy"}, "description": "Default auto"},
		},
		"required": []string{"query"},
	}
}

func (t *WebSearchTool) doSearch(ctx context.Context, buildReq func() (*http.Request, error), proxyMode string) (*http.Response, error) {
	if t.Client != nil {
		req, err := buildReq()
		if err != nil {
			return nil, err
		}
		return t.Client.Do(req)
	}
	resp, _, err := doHTTPWithProxyMode(ctx, buildReq, proxyMode, 20*time.Second)
	return resp, err
}

func (t *WebSearchTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Query      string `json:"query"`
		MaxResults int    `json:"max_results"`
		Proxy      string `json:"proxy"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if args.MaxResults <= 0 || args.MaxResults > 10 {
		args.MaxResults = 5
	}
	if t.TavilyKey != "" {
		if out, err := t.searchTavily(ctx, args.Query, args.MaxResults, args.Proxy); err == nil {
			return out, nil
		}
	}
	if t.BraveKey != "" {
		if out, err := t.searchBrave(ctx, args.Query, args.MaxResults, args.Proxy); err == nil {
			return out, nil
		}
	}
	return t.searchDDG(ctx, args.Query, args.MaxResults, args.Proxy)
}

func (t *WebSearchTool) searchTavily(ctx context.Context, query string, maxResults int, proxyMode string) (string, error) {
	payload, _ := json.Marshal(map[string]any{
		"api_key":     t.TavilyKey,
		"query":       query,
		"max_results": maxResults,
	})
	resp, err := t.doSearch(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	}, proxyMode)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("tavily HTTP %d", resp.StatusCode)
	}
	var res struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", err
	}
	var sb strings.Builder
	for i, r := range res.Results {
		sb.WriteString(fmt.Sprintf("%d. %s\n   URL: %s\n   %s\n\n", i+1, r.Title, r.URL, r.Content))
	}
	if sb.Len() == 0 {
		return "No search results.", nil
	}
	return sb.String(), nil
}

func (t *WebSearchTool) searchBrave(ctx context.Context, query string, maxResults int, proxyMode string) (string, error) {
	u := "https://api.search.brave.com/res/v1/web/search?q=" + url.QueryEscape(query) + fmt.Sprintf("&count=%d", maxResults)
	resp, err := t.doSearch(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Subscription-Token", t.BraveKey)
		return req, nil
	}, proxyMode)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("brave HTTP %d", resp.StatusCode)
	}
	var res struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", err
	}
	var sb strings.Builder
	for i, r := range res.Web.Results {
		sb.WriteString(fmt.Sprintf("%d. %s\n   URL: %s\n   %s\n\n", i+1, r.Title, r.URL, r.Description))
	}
	if sb.Len() == 0 {
		return "No search results.", nil
	}
	return sb.String(), nil
}

var ddgLinkRe = regexp.MustCompile(`<a[^>]+class="result-link"[^>]+href="([^"]+)"[^>]*>(.*?)</a>`)

func (t *WebSearchTool) searchDDG(ctx context.Context, query string, maxResults int, proxyMode string) (string, error) {
	u := "https://lite.duckduckgo.com/lite/?q=" + url.QueryEscape(query)
	resp, err := t.doSearch(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64)")
		return req, nil
	}, proxyMode)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return "", err
	}
	matches := ddgLinkRe.FindAllStringSubmatch(string(raw), maxResults)
	if len(matches) == 0 {
		return "No search results returned.", nil
	}
	var sb strings.Builder
	for i, m := range matches {
		sb.WriteString(fmt.Sprintf("%d. %s\n   URL: %s\n\n", i+1, strings.TrimSpace(stripHTML(m[2])), html.UnescapeString(m[1])))
	}
	return sb.String(), nil
}

var (
	reScript = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>|(?is)<style[^>]*>.*?</style>|(?is)<noscript[^>]*>.*?</noscript>`)
	reTags   = regexp.MustCompile(`<[^>]+>`)
	reSpaces = regexp.MustCompile(`[ \t\r]+`)
	reBlanks = regexp.MustCompile(`\n{3,}`)
)

func stripHTML(s string) string {
	s = reScript.ReplaceAllString(s, " ")
	s = reTags.ReplaceAllString(s, "\n")
	s = html.UnescapeString(s)
	s = reSpaces.ReplaceAllString(s, " ")
	lines := strings.Split(s, "\n")
	var clean []string
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln != "" {
			clean = append(clean, ln)
		}
	}
	return reBlanks.ReplaceAllString(strings.Join(clean, "\n"), "\n\n")
}
