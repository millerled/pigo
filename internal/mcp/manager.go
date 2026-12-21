package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcpproto "github.com/mark3labs/mcp-go/mcp"
	"github.com/millerled/pigo/internal/config"
	"github.com/millerled/pigo/internal/llm"
	"github.com/millerled/pigo/internal/tools"
)

type ServerStatus struct {
	Name      string
	Transport string
	Mode      string
	Connected bool
	ToolCount int
	Error     string
}

type managedServer struct {
	name     string
	cfg      config.MCPServer
	reconnMu sync.Mutex
	client   *mcpclient.Client
	tools    []mcpproto.Tool
	status   ServerStatus
}

// Manager manages Streamable HTTP and Stdio MCP connections and registers tools.
type Manager struct {
	mu      sync.RWMutex
	servers map[string]*managedServer
}

func NewManager() *Manager {
	return &Manager{
		servers: make(map[string]*managedServer),
	}
}

// ConnectAll connects to all enabled MCP servers (non-fatal on individual failures).
func (m *Manager) ConnectAll(ctx context.Context, cfgs map[string]config.MCPServer) {
	names := make([]string, 0, len(cfgs))
	for k := range cfgs {
		names = append(names, k)
	}
	sort.Strings(names)

	for _, name := range names {
		srvCfg := cfgs[name]
		if !srvCfg.IsEnabled() {
			continue
		}
		if err := m.connectOne(ctx, name, srvCfg); err != nil {
			log.Printf("[mcp] %s unavailable (non-fatal): %v", name, err)
		}
	}
}

func (m *Manager) connectOne(ctx context.Context, name string, srvCfg config.MCPServer) error {
	timeout := time.Duration(srvCfg.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ms := &managedServer{
		name: name,
		cfg:  srvCfg,
		status: ServerStatus{
			Name:      name,
			Transport: srvCfg.Transport,
			Mode:      srvCfg.Mode,
		},
	}

	c, err := m.dial(cctx, srvCfg, timeout)
	if err != nil {
		ms.status.Error = err.Error()
		m.mu.Lock()
		m.servers[name] = ms
		m.mu.Unlock()
		return err
	}

	if err := c.Start(cctx); err != nil {
		_ = c.Close()
		ms.status.Error = err.Error()
		m.mu.Lock()
		m.servers[name] = ms
		m.mu.Unlock()
		return err
	}

	initReq := mcpproto.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcpproto.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcpproto.Implementation{Name: "pigo", Version: "1.0.0"}
	if _, err := c.Initialize(cctx, initReq); err != nil {
		_ = c.Close()
		ms.status.Error = err.Error()
		m.mu.Lock()
		m.servers[name] = ms
		m.mu.Unlock()
		return err
	}

	listResp, err := c.ListTools(cctx, mcpproto.ListToolsRequest{})
	if err != nil {
		_ = c.Close()
		ms.status.Error = err.Error()
		m.mu.Lock()
		m.servers[name] = ms
		m.mu.Unlock()
		return err
	}

	ms.client = c
	ms.tools = listResp.Tools
	ms.status.Connected = true
	ms.status.ToolCount = len(listResp.Tools)

	m.mu.Lock()
	if prev, ok := m.servers[name]; ok && prev.client != nil && prev.client != c {
		_ = prev.client.Close()
	}
	m.servers[name] = ms
	m.mu.Unlock()
	log.Printf("[mcp] %s connected (%s, %d tools, mode=%s)", name, srvCfg.Transport, len(listResp.Tools), srvCfg.Mode)
	return nil
}

func (m *Manager) reconnect(ctx context.Context, name string) error {
	m.mu.RLock()
	ms, ok := m.servers[name]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("MCP server %q is not configured", name)
	}
	ms.reconnMu.Lock()
	defer ms.reconnMu.Unlock()
	// Re-check after acquiring reconnect lock in case another goroutine already reconnected.
	m.mu.RLock()
	cur := m.servers[name]
	m.mu.RUnlock()
	if cur != nil && cur.status.Connected && cur.client != nil {
		return nil
	}
	log.Printf("[mcp] reconnecting %s...", name)
	return m.connectOne(ctx, name, ms.cfg)
}

func isReconnectableMCPError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, kw := range []string{
		"404", "session", "eof", "broken pipe", "closed", "connection reset",
		"connection refused", "timeout", "deadline exceeded", "transport",
	} {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

func (m *Manager) dial(_ context.Context, srvCfg config.MCPServer, timeout time.Duration) (*mcpclient.Client, error) {
	switch strings.ToLower(srvCfg.Transport) {
	case "http", "streamable_http", "streamable-http":
		targetURL := strings.TrimSpace(srvCfg.URL)
		headers := make(map[string]string)
		for k, v := range srvCfg.Headers {
			headers[k] = v
		}
		if srvCfg.AuthFile != "" {
			auth, err := config.LoadMCPAuthFile(srvCfg.AuthFile)
			if err != nil {
				return nil, fmt.Errorf("load auth_file %s: %w", srvCfg.AuthFile, err)
			}
			if targetURL == "" {
				targetURL = auth.URL
			}
			if auth.BearerToken != "" && headers["Authorization"] == "" {
				headers["Authorization"] = "Bearer " + auth.BearerToken
			}
		}
		if targetURL == "" {
			return nil, fmt.Errorf("missing url")
		}
		httpCli := llm.NewHTTPClient(srvCfg.Proxy, timeout)
		opts := []transport.StreamableHTTPCOption{
			transport.WithHTTPBasicClient(httpCli),
			transport.WithHTTPTimeout(timeout),
		}
		if len(headers) > 0 {
			opts = append(opts, transport.WithHTTPHeaders(headers))
		}
		return mcpclient.NewStreamableHttpClient(targetURL, opts...)

	case "stdio":
		if strings.TrimSpace(srvCfg.Command) == "" {
			return nil, fmt.Errorf("missing command for stdio MCP")
		}
		env := os.Environ()
		for k, v := range srvCfg.Env {
			env = append(env, k+"="+v)
		}
		return mcpclient.NewStdioMCPClient(srvCfg.Command, env, srvCfg.Args...)

	default:
		return nil, fmt.Errorf("unsupported transport %q", srvCfg.Transport)
	}
}

// RegisterTools registers direct tools and (if any proxy servers exist) proxy tools into reg.
func (m *Manager) RegisterTools(reg *tools.Registry) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	hasProxy := false
	for _, ms := range m.servers {
		if ms.cfg.Mode != "direct" {
			hasProxy = true
		}
		if !ms.status.Connected {
			continue
		}
		if ms.cfg.Mode == "direct" {
			for _, mt := range ms.tools {
				reg.Register(&directMCPTool{
					mgr:        m,
					serverName: ms.name,
					tool:       mt,
				})
			}
		}
	}
	if hasProxy {
		reg.Register(&proxyListTool{mgr: m})
		reg.Register(&proxyCallTool{mgr: m})
	}
}

// HasConnected returns true if the named server is connected.
func (m *Manager) HasConnected(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ms, ok := m.servers[name]
	return ok && ms.status.Connected
}

// Statuses returns sorted status entries for all configured servers.
func (m *Manager) Statuses() []ServerStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ServerStatus, 0, len(m.servers))
	for _, ms := range m.servers {
		out = append(out, ms.status)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// CallTool invokes toolName on serverName, transparently reconnecting once if disconnected or dropped.
func (m *Manager) CallTool(ctx context.Context, serverName, toolName string, args map[string]any) (string, error) {
	m.mu.RLock()
	ms, ok := m.servers[serverName]
	m.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("MCP server %q is not configured", serverName)
	}
	if !ms.status.Connected || ms.client == nil {
		if recErr := m.reconnect(ctx, serverName); recErr != nil {
			return "", fmt.Errorf("MCP server %q disconnected and reconnect failed: %w", serverName, recErr)
		}
		m.mu.RLock()
		ms = m.servers[serverName]
		m.mu.RUnlock()
		if ms == nil || !ms.status.Connected || ms.client == nil {
			return "", fmt.Errorf("MCP server %q is not connected", serverName)
		}
	}

	req := mcpproto.CallToolRequest{}
	req.Params.Name = toolName
	req.Params.Arguments = args

	res, err := ms.client.CallTool(ctx, req)
	if err != nil && isReconnectableMCPError(err) {
		m.mu.Lock()
		if cur, exists := m.servers[serverName]; exists && cur == ms {
			cur.status.Connected = false
			cur.status.Error = err.Error()
		}
		m.mu.Unlock()
		if recErr := m.reconnect(ctx, serverName); recErr == nil {
			m.mu.RLock()
			ms = m.servers[serverName]
			m.mu.RUnlock()
			if ms != nil && ms.client != nil {
				res, err = ms.client.CallTool(ctx, req)
			}
		}
	}
	if err != nil {
		return "", err
	}
	formatted := formatCallResult(res)
	if res != nil && res.IsError {
		return formatted, fmt.Errorf("mcp tool %s/%s error: %s", serverName, toolName, formatted)
	}
	return formatted, nil
}

func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ms := range m.servers {
		if ms.client != nil {
			_ = ms.client.Close()
		}
	}
}

func formatCallResult(res *mcpproto.CallToolResult) string {
	if res == nil {
		return ""
	}
	var parts []string
	for _, c := range res.Content {
		switch tc := c.(type) {
		case mcpproto.TextContent:
			parts = append(parts, tc.Text)
		case *mcpproto.TextContent:
			parts = append(parts, tc.Text)
		default:
			if b, err := json.Marshal(c); err == nil {
				parts = append(parts, string(b))
			}
		}
	}
	out := strings.Join(parts, "\n")
	if res.IsError && !strings.HasPrefix(out, "error") {
		out = "MCP tool error: " + out
	}
	return out
}

// --- Direct MCP Tool wrapper ---

type directMCPTool struct {
	mgr        *Manager
	serverName string
	tool       mcpproto.Tool
}

func (t *directMCPTool) Name() string {
	return "mcp__" + sanitizeToolPart(t.serverName) + "__" + sanitizeToolPart(t.tool.Name)
}

func (t *directMCPTool) Description() string {
	return fmt.Sprintf("[%s MCP] %s", t.serverName, t.tool.Description)
}

func (t *directMCPTool) Parameters() map[string]any {
	b, err := json.Marshal(t.tool.InputSchema)
	if err != nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil || len(m) == 0 {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	if _, ok := m["type"]; !ok {
		m["type"] = "object"
	}
	return m
}

func (t *directMCPTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	return t.mgr.CallTool(ctx, t.serverName, t.tool.Name, args)
}

// --- Proxy MCP Tools (token-saving lazy discovery) ---

type proxyListTool struct{ mgr *Manager }

func (t *proxyListTool) Name() string { return "mcp_list_tools" }
func (t *proxyListTool) Description() string {
	return "List tools available on proxy-mode MCP servers (e.g. acp-hub)."
}
func (t *proxyListTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"server": map[string]any{"type": "string", "description": "Optional server name filter"},
		},
	}
}

func (t *proxyListTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Server string `json:"server"`
	}
	_ = json.Unmarshal(raw, &args)

	// Transparently try reconnecting disconnected matching proxy servers once.
	t.mgr.mu.RLock()
	var toReconnect []string
	for name, ms := range t.mgr.servers {
		if ms.cfg.Mode == "direct" {
			continue
		}
		if args.Server != "" && name != args.Server {
			continue
		}
		if !ms.status.Connected {
			toReconnect = append(toReconnect, name)
		}
	}
	t.mgr.mu.RUnlock()
	for _, name := range toReconnect {
		_ = t.mgr.reconnect(ctx, name)
	}

	t.mgr.mu.RLock()
	defer t.mgr.mu.RUnlock()

	var sb strings.Builder
	for _, ms := range t.mgr.servers {
		if !ms.status.Connected || ms.cfg.Mode == "direct" {
			continue
		}
		if args.Server != "" && ms.name != args.Server {
			continue
		}
		sb.WriteString(fmt.Sprintf("Server: %s (%d tools)\n", ms.name, len(ms.tools)))
		for _, mt := range ms.tools {
			schemaBytes, _ := json.Marshal(mt.InputSchema)
			sb.WriteString(fmt.Sprintf("- %s: %s | schema=%s\n", mt.Name, mt.Description, string(schemaBytes)))
		}
		sb.WriteByte('\n')
	}
	if sb.Len() == 0 {
		return "No proxy-mode MCP tools available.", nil
	}
	return sb.String(), nil
}

type proxyCallTool struct{ mgr *Manager }

func (t *proxyCallTool) Name() string        { return "mcp_call_tool" }
func (t *proxyCallTool) Description() string { return "Call a tool on a proxy-mode MCP server." }
func (t *proxyCallTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"server":    map[string]any{"type": "string"},
			"tool":      map[string]any{"type": "string"},
			"arguments": map[string]any{"type": "object"},
		},
		"required": []string{"server", "tool"},
	}
}

func (t *proxyCallTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Server    string         `json:"server"`
		Tool      string         `json:"tool"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if args.Arguments == nil {
		args.Arguments = map[string]any{}
	}
	return t.mgr.CallTool(ctx, args.Server, args.Tool, args.Arguments)
}

func sanitizeToolPart(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}
