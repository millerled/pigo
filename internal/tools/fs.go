package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

func absPath(defaultCwd, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return defaultCwd
	}
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(defaultCwd, p)
}

// --- read_file ---

type ReadFileTool struct {
	Cwd    string
	OnRead func(path string)
}

func (t *ReadFileTool) Name() string        { return "read_file" }
func (t *ReadFileTool) Description() string { return "Read a text file with 1-based line numbers." }
func (t *ReadFileTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":       map[string]any{"type": "string", "description": "File path (absolute or relative to cwd)"},
			"start_line": map[string]any{"type": "integer", "description": "1-based start line (optional)"},
			"end_line":   map[string]any{"type": "integer", "description": "1-based end line inclusive (optional)"},
		},
		"required": []string{"path"},
	}
}

func (t *ReadFileTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	full := absPath(t.Cwd, args.Path)
	switch strings.ToLower(filepath.Ext(full)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".bmp":
		return "这是一张图片文件（" + full + "），请改用 inspect_image 工具直接识图，或用 send_media 发送给用户。", nil
	}
	if t.OnRead != nil {
		t.OnRead(full)
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	start := 1
	if args.StartLine > 0 {
		start = args.StartLine
	}
	end := len(lines)
	if args.EndLine > 0 && args.EndLine < end {
		end = args.EndLine
	}
	if start > len(lines) {
		return fmt.Sprintf("(file has %d lines; start_line=%d is past EOF)", len(lines), start), nil
	}
	if end < start {
		end = start
	}
	if end-start+1 > 500 {
		end = start + 499
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("File: %s (lines %d-%d of %d)\n", full, start, end, len(lines)))
	for i := start; i <= end; i++ {
		sb.WriteString(fmt.Sprintf("%d: %s\n", i, lines[i-1]))
	}
	return sb.String(), nil
}

// --- write_file ---

type WriteFileTool struct{ Cwd string }

func (t *WriteFileTool) Name() string        { return "write_file" }
func (t *WriteFileTool) Description() string { return "Create or overwrite a file (or append if append=true). Creates parent directories automatically." }
func (t *WriteFileTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":    map[string]any{"type": "string"},
			"content": map[string]any{"type": "string"},
			"append":  map[string]any{"type": "boolean"},
		},
		"required": []string{"path", "content"},
	}
}

func (t *WriteFileTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
		Append  bool   `json:"append"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	full := absPath(t.Cwd, args.Path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return "", err
	}
	if args.Append {
		f, err := os.OpenFile(full, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return "", err
		}
		defer f.Close()
		n, err := f.WriteString(args.Content)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Appended %d bytes to %s", n, full), nil
	}
	if err := os.WriteFile(full, []byte(args.Content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("Wrote %d bytes to %s", len(args.Content), full), nil
}

// --- edit_file ---

type EditFileTool struct{ Cwd string }

func (t *EditFileTool) Name() string        { return "edit_file" }
func (t *EditFileTool) Description() string { return "Replace exact old_text with new_text in an existing file." }
func (t *EditFileTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":        map[string]any{"type": "string"},
			"old_text":    map[string]any{"type": "string"},
			"new_text":    map[string]any{"type": "string"},
			"replace_all": map[string]any{"type": "boolean"},
		},
		"required": []string{"path", "old_text", "new_text"},
	}
}

func (t *EditFileTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path       string `json:"path"`
		OldText    string `json:"old_text"`
		NewText    string `json:"new_text"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if args.OldText == "" {
		return "", fmt.Errorf("old_text must not be empty")
	}
	full := absPath(t.Cwd, args.Path)
	rawBytes, err := os.ReadFile(full)
	if err != nil {
		return "", err
	}
	content := string(rawBytes)
	count := strings.Count(content, args.OldText)
	if count == 0 {
		return "", fmt.Errorf("old_text not found in %s", full)
	}
	if count > 1 && !args.ReplaceAll {
		return "", fmt.Errorf("old_text matched %d times in %s; provide more context or set replace_all=true", count, full)
	}
	var updated string
	if args.ReplaceAll {
		updated = strings.ReplaceAll(content, args.OldText, args.NewText)
	} else {
		updated = strings.Replace(content, args.OldText, args.NewText, 1)
	}
	if err := os.WriteFile(full, []byte(updated), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("Replaced %d occurrence(s) in %s", count, full), nil
}

// --- list_dir ---

type ListDirTool struct{ Cwd string }

func (t *ListDirTool) Name() string        { return "list_dir" }
func (t *ListDirTool) Description() string { return "List files and directories in a tree (skips .git, node_modules, .venv)." }
func (t *ListDirTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":      map[string]any{"type": "string"},
			"max_depth": map[string]any{"type": "integer", "description": "Default 2"},
		},
	}
}

func (t *ListDirTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path     string `json:"path"`
		MaxDepth int    `json:"max_depth"`
	}
	_ = json.Unmarshal(raw, &args)
	if args.MaxDepth <= 0 {
		args.MaxDepth = 2
	}
	root := absPath(t.Cwd, args.Path)
	var sb strings.Builder
	count := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p == root {
			return nil
		}
		name := d.Name()
		if d.IsDir() && (name == ".git" || name == "node_modules" || name == ".venv" || name == "__pycache__") {
			return filepath.SkipDir
		}
		rel, _ := filepath.Rel(root, p)
		depth := strings.Count(rel, string(filepath.Separator)) + 1
		if depth > args.MaxDepth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		indent := strings.Repeat("  ", depth-1)
		if d.IsDir() {
			sb.WriteString(fmt.Sprintf("%s%s/\n", indent, name))
		} else {
			info, _ := d.Info()
			sz := int64(0)
			if info != nil {
				sz = info.Size()
			}
			sb.WriteString(fmt.Sprintf("%s%s (%d B)\n", indent, name, sz))
		}
		count++
		if count >= 300 {
			sb.WriteString("... (truncated at 300 entries)\n")
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if count == 0 {
		return "(empty directory)", nil
	}
	return sb.String(), nil
}

// --- grep_files ---

type GrepFilesTool struct{ Cwd string }

func (t *GrepFilesTool) Name() string        { return "grep_files" }
func (t *GrepFilesTool) Description() string { return "Search for a regex pattern across files in a directory." }
func (t *GrepFilesTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{"type": "string"},
			"path":    map[string]any{"type": "string"},
			"glob":    map[string]any{"type": "string", "description": "Optional filename pattern like *.go"},
		},
		"required": []string{"pattern"},
	}
}

func (t *GrepFilesTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Glob    string `json:"glob"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	re, err := regexp.Compile(args.Pattern)
	if err != nil {
		return "", fmt.Errorf("invalid regex: %w", err)
	}
	root := absPath(t.Cwd, args.Path)
	var sb strings.Builder
	matches := 0

	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "node_modules" || name == ".venv" || name == "__pycache__" {
				return filepath.SkipDir
			}
			return nil
		}
		if args.Glob != "" {
			if ok, _ := filepath.Match(args.Glob, name); !ok {
				return nil
			}
		}
		info, err := d.Info()
		if err != nil || info.Size() > 2*1024*1024 {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		scanner := bufio.NewScanner(f)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := scanner.Text()
			if re.MatchString(line) {
				rel, _ := filepath.Rel(root, p)
				if len(line) > 200 {
					line = line[:197] + "..."
				}
				sb.WriteString(fmt.Sprintf("%s:%d: %s\n", rel, lineNo, line))
				matches++
				if matches >= 100 {
					sb.WriteString("... (stopped at 100 matches)\n")
					return filepath.SkipAll
				}
			}
		}
		return nil
	})
	if matches == 0 {
		return "No matches found.", nil
	}
	return sb.String(), nil
}
