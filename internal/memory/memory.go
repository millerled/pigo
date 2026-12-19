package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type cachedFile struct {
	modTime time.Time
	content string
}

// Loader reads local personal-memory views (SOUL.md, RESIDENT.md) with mtime caching.
type Loader struct {
	viewsDir    string
	injectFiles []string
	mu          sync.RWMutex
	cache       map[string]cachedFile
}

// NewLoader creates a Loader for the given views directory and file list.
func NewLoader(viewsDir string, injectFiles []string) *Loader {
	return &Loader{
		viewsDir:    viewsDir,
		injectFiles: injectFiles,
		cache:       make(map[string]cachedFile),
	}
}

// ReadView reads a named file from viewsDir, returning cached content if mtime is unchanged.
func (l *Loader) ReadView(name string) (string, bool) {
	if l.viewsDir == "" {
		return "", false
	}
	full := filepath.Join(l.viewsDir, name)
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		return "", false
	}

	l.mu.RLock()
	if c, ok := l.cache[name]; ok && c.modTime.Equal(info.ModTime()) {
		l.mu.RUnlock()
		return c.content, true
	}
	l.mu.RUnlock()

	raw, err := os.ReadFile(full)
	if err != nil {
		return "", false
	}
	text := strings.TrimSpace(string(raw))

	l.mu.Lock()
	l.cache[name] = cachedFile{modTime: info.ModTime(), content: text}
	l.mu.Unlock()
	return text, true
}

// BuildPromptSection returns the formatted memory injection block for the system prompt.
func (l *Loader) BuildPromptSection(hasMemoryMCP bool) string {
	var sb strings.Builder

	for _, fname := range l.injectFiles {
		if content, ok := l.ReadView(fname); ok && content != "" {
			sb.WriteString(fmt.Sprintf("## %s\n%s\n\n", fname, content))
		}
	}

	if hasMemoryMCP {
		sb.WriteString(`## 个人记忆系统 (personal_memory MCP)
- 跨会话长期记忆统一读写 personal_memory MCP。
- **何时主动调用 recall / person_graph / search_sources**：涉及个人长期偏好、历史决定、人物关系、跨会话项目续接，或用户提到“之前/上次/老规矩/我记得”。
- **何时禁止强行调用**：纯一次性通用问答、语法查询、局部代码检查，或“好的/继续”等短消息。
- **写入规范**：已验证的踩坑/修复用 record_lesson；长期偏好/决策/状态用 propose_memory（严禁写入任何密钥、Token 或密码）；参考 [provisional] 条目时保留不确定性。
`)
	}
	return strings.TrimSpace(sb.String())
}
