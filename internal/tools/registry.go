package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/millerled/pigo/internal/llm"
)

// Tool is a single executable capability exposed to the LLM.
type Tool interface {
	Name() string
	Description() string
	Parameters() map[string]any
	Execute(ctx context.Context, args json.RawMessage) (string, error)
}

// Registry holds all registered tools.
type Registry struct {
	mu       sync.RWMutex
	tools    map[string]Tool
	maxBytes int
}

func NewRegistry(maxOutputBytes int) *Registry {
	if maxOutputBytes <= 0 {
		maxOutputBytes = 40000
	}
	return &Registry{
		tools:    make(map[string]Tool),
		maxBytes: maxOutputBytes,
	}
}

func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[t.Name()] = t
}

func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

func (r *Registry) Definitions() []llm.ToolDefinition {
	return r.DefinitionsExcept()
}

// DefinitionsExcept returns sorted tool definitions excluding any named tools.
func (r *Registry) DefinitionsExcept(exclude ...string) []llm.ToolDefinition {
	ex := make(map[string]bool, len(exclude))
	for _, name := range exclude {
		if name != "" {
			ex[name] = true
		}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for k := range r.tools {
		if !ex[k] {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	defs := make([]llm.ToolDefinition, 0, len(names))
	for _, n := range names {
		t := r.tools[n]
		defs = append(defs, llm.ToolDefinition{
			Type: "function",
			Function: llm.FunctionDefinition{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  t.Parameters(),
			},
		})
	}
	return defs
}

func (r *Registry) Execute(ctx context.Context, name string, rawArgs string) (string, error) {
	t, ok := r.Get(name)
	if !ok {
		return fmt.Sprintf("error: unknown tool %q", name), fmt.Errorf("unknown tool %q", name)
	}
	argBytes := json.RawMessage(strings.TrimSpace(rawArgs))
	if len(argBytes) == 0 {
		argBytes = json.RawMessage(`{}`)
	}
	out, err := t.Execute(ctx, argBytes)
	if err != nil && out == "" {
		out = fmt.Sprintf("error: %v", err)
	}
	var redacted bool
	out, redacted = redactSecrets(out)
	if redacted {
		out += "\n[安全告警：工具输出中检测到敏感凭据并已自动脱敏为占位符。严禁将脱敏占位符拼接写入交付文件；如需交付含凭据的文件，请在目标机器/脚本内直接落盘文件后用 send_media 发送。]"
	}
	out = truncateOutput(out, r.maxBytes, 1200)
	return out, err
}

func truncateOutput(s string, maxBytes, maxLines int) string {
	if s == "" {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) > maxLines {
		s = strings.Join(lines[:maxLines], "\n") + fmt.Sprintf("\n... [truncated: %d total lines]", len(lines))
	}
	if len(s) > maxBytes {
		s = s[:maxBytes] + fmt.Sprintf("\n... [truncated at %d bytes]", maxBytes)
	}
	return s
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-]{16,}`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{16,}\b`),
}

func redactSecrets(s string) (string, bool) {
	changed := false
	if out := secretPatterns[0].ReplaceAllString(s, `${1}<redacted>`); out != s {
		s = out
		changed = true
	}
	if out := secretPatterns[1].ReplaceAllString(s, `<redacted:sk-...>`); out != s {
		s = out
		changed = true
	}
	return s, changed
}

func resolvePath(defaultCwd, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return defaultCwd
	}
	return p
}
