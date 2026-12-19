package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/millerled/pigo/internal/skills"
	"gopkg.in/yaml.v3"
)

const maxUserSkills = 40

// SkillManageTool creates, patches, lists, and archives user skills under ~/.pigo/skills/.
type SkillManageTool struct {
	UserSkillsDir string
	OnChange      func()
}

func (t *SkillManageTool) Name() string { return "skill_manage" }
func (t *SkillManageTool) Description() string {
	return "Create, patch, list, or archive reusable personal skills in ~/.pigo/skills/<name>/SKILL.md (Hermes-style self-learning)."
}
func (t *SkillManageTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":       map[string]any{"type": "string", "enum": []string{"create", "patch", "list", "archive"}},
			"name":         map[string]any{"type": "string", "description": "Skill slug (lowercase letters, digits, hyphens, underscores)"},
			"description":  map[string]any{"type": "string", "description": "One-sentence summary of when to use this skill"},
			"triggers":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional trigger phrases"},
			"content":      map[string]any{"type": "string", "description": "Markdown body with exact steps, commands, and pitfalls"},
			"old_text":     map[string]any{"type": "string", "description": "For patch: exact text to replace"},
			"new_text":     map[string]any{"type": "string", "description": "For patch: replacement text"},
			"auto_created": map[string]any{"type": "boolean", "description": "Mark as auto-distilled skill"},
		},
		"required": []string{"action"},
	}
}

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func NormalizeSlug(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = strings.ReplaceAll(s, " ", "-")
	s = strings.ReplaceAll(s, "/", "-")
	var sb strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			sb.WriteRune(r)
		}
	}
	res := strings.Trim(sb.String(), "-_")
	if len(res) > 64 {
		res = res[:64]
	}
	return res
}

func (t *SkillManageTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Action      string   `json:"action"`
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Triggers    []string `json:"triggers"`
		Content     string   `json:"content"`
		OldText     string   `json:"old_text"`
		NewText     string   `json:"new_text"`
		AutoCreated bool     `json:"auto_created"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}

	if err := os.MkdirAll(t.UserSkillsDir, 0o755); err != nil {
		return "", err
	}

	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "list":
		found := skills.Discover([]string{t.UserSkillsDir})
		if len(found) == 0 {
			return "No personal skills in " + t.UserSkillsDir, nil
		}
		var sb strings.Builder
		for _, s := range found {
			sb.WriteString(fmt.Sprintf("- %s (uses=%d, auto=%v): %s\n", s.Name, s.UseCount, s.AutoCreated, s.Description))
		}
		return strings.TrimSpace(sb.String()), nil

	case "create":
		slug := NormalizeSlug(args.Name)
		if !slugRe.MatchString(slug) {
			return "", fmt.Errorf("invalid skill name %q (use lowercase ASCII letters, digits, - or _)", args.Name)
		}
		if strings.TrimSpace(args.Description) == "" || strings.TrimSpace(args.Content) == "" {
			return "", fmt.Errorf("description and content are required for create")
		}
		existing := skills.Discover([]string{t.UserSkillsDir})
		if len(existing) >= maxUserSkills {
			return "", fmt.Errorf("personal skill cap (%d) reached; patch or archive an unused skill first", maxUserSkills)
		}
		skillDir := filepath.Join(t.UserSkillsDir, slug)
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			return "", err
		}
		fm := struct {
			Name        string   `yaml:"name"`
			Description string   `yaml:"description"`
			Triggers    []string `yaml:"triggers,omitempty"`
			UseCount    int      `yaml:"use_count"`
			LastUsedAt  string   `yaml:"last_used_at,omitempty"`
			AutoCreated bool     `yaml:"auto_created,omitempty"`
		}{
			Name:        slug,
			Description: strings.TrimSpace(args.Description),
			Triggers:    args.Triggers,
			UseCount:    0,
			LastUsedAt:  time.Now().Format("2006-01-02"),
			AutoCreated: args.AutoCreated,
		}
		fmBytes, _ := yaml.Marshal(&fm)
		body := fmt.Sprintf("---\n%s\n---\n\n# %s\n\n%s\n", strings.TrimSpace(string(fmBytes)), slug, strings.TrimSpace(args.Content))
		skPath := filepath.Join(skillDir, "SKILL.md")
		if err := os.WriteFile(skPath, []byte(body), 0o644); err != nil {
			return "", err
		}
		if t.OnChange != nil {
			t.OnChange()
		}
		return fmt.Sprintf("Created skill %q at %s (hot-reloaded).", slug, skPath), nil

	case "patch":
		slug := NormalizeSlug(args.Name)
		skPath := filepath.Join(t.UserSkillsDir, slug, "SKILL.md")
		rawBytes, err := os.ReadFile(skPath)
		if err != nil {
			return "", fmt.Errorf("skill %q not found: %w", slug, err)
		}
		cur := string(rawBytes)
		var updated string
		if args.OldText != "" {
			if !strings.Contains(cur, args.OldText) {
				return "", fmt.Errorf("old_text not found in %s", skPath)
			}
			updated = strings.Replace(cur, args.OldText, args.NewText, 1)
		} else if strings.TrimSpace(args.Content) != "" {
			updated = strings.TrimRight(cur, "\r\n") + "\n\n" + strings.TrimSpace(args.Content) + "\n"
		} else {
			return "", fmt.Errorf("patch requires either old_text+new_text or content")
		}
		if err := os.WriteFile(skPath, []byte(updated), 0o644); err != nil {
			return "", err
		}
		if t.OnChange != nil {
			t.OnChange()
		}
		return fmt.Sprintf("Patched skill %q (hot-reloaded).", slug), nil

	case "archive":
		slug := NormalizeSlug(args.Name)
		srcDir := filepath.Join(t.UserSkillsDir, slug)
		if _, err := os.Stat(srcDir); err != nil {
			return "", fmt.Errorf("skill %q not found", slug)
		}
		archDir := filepath.Join(t.UserSkillsDir, "_archived")
		if err := os.MkdirAll(archDir, 0o755); err != nil {
			return "", err
		}
		dstDir := filepath.Join(archDir, fmt.Sprintf("%s_%s", slug, time.Now().Format("20060102-150405")))
		if err := os.Rename(srcDir, dstDir); err != nil {
			return "", err
		}
		if t.OnChange != nil {
			t.OnChange()
		}
		return fmt.Sprintf("Archived skill %q to %s.", slug, dstDir), nil

	default:
		return "", fmt.Errorf("unknown action %q (expected create, patch, list, archive)", args.Action)
	}
}
