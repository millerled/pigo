package skills

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Skill holds metadata for a progressively-loaded SKILL.md.
type Skill struct {
	Name        string
	Description string
	Triggers    []string
	UseCount    int
	LastUsedAt  string
	AutoCreated bool
	UserOwned   bool
	Path        string
}

type frontmatter struct {
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Triggers    []string `yaml:"triggers,omitempty"`
	UseCount    int      `yaml:"use_count,omitempty"`
	LastUsedAt  string   `yaml:"last_used_at,omitempty"`
	AutoCreated bool     `yaml:"auto_created,omitempty"`
}

// Discover scans configured directories (up to 2 levels deep) for SKILL.md files.
// Skills inside the first directory (user skills dir) are marked UserOwned and sorted first.
func Discover(dirs []string) []Skill {
	seen := make(map[string]bool)
	var userSkills []Skill
	var sharedSkills []Skill

	for dirIdx, root := range dirs {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		isUserDir := dirIdx == 0
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		addSkill := func(sk Skill) {
			if seen[sk.Name] {
				return
			}
			seen[sk.Name] = true
			sk.UserOwned = isUserDir
			if isUserDir {
				userSkills = append(userSkills, sk)
			} else {
				sharedSkills = append(sharedSkills, sk)
			}
		}

		if sk, ok := parseSkillFile(filepath.Join(root, "SKILL.md")); ok {
			addSkill(sk)
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || strings.HasPrefix(e.Name(), "_") {
				continue
			}
			sub1 := filepath.Join(root, e.Name())
			if sk, ok := parseSkillFile(filepath.Join(sub1, "SKILL.md")); ok {
				addSkill(sk)
				continue
			}
			subEntries, err := os.ReadDir(sub1)
			if err != nil {
				continue
			}
			for _, se := range subEntries {
				if !se.IsDir() || strings.HasPrefix(se.Name(), ".") || strings.HasPrefix(se.Name(), "_") {
					continue
				}
				if sk, ok := parseSkillFile(filepath.Join(sub1, se.Name(), "SKILL.md")); ok {
					addSkill(sk)
				}
			}
		}
	}

	sort.Slice(userSkills, func(i, j int) bool { return userSkills[i].Name < userSkills[j].Name })
	sort.Slice(sharedSkills, func(i, j int) bool { return sharedSkills[i].Name < sharedSkills[j].Name })
	return append(userSkills, sharedSkills...)
}

func parseSkillFile(path string) (Skill, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Skill{}, false
	}
	text := string(raw)
	if !strings.HasPrefix(text, "---") {
		return Skill{}, false
	}
	rest := text[3:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return Skill{}, false
	}
	var fm frontmatter
	if err := yaml.Unmarshal([]byte(rest[:end]), &fm); err != nil {
		return Skill{}, false
	}
	fm.Name = strings.TrimSpace(fm.Name)
	fm.Description = strings.TrimSpace(fm.Description)
	if fm.Name == "" {
		fm.Name = filepath.Base(filepath.Dir(path))
	}
	return Skill{
		Name:        fm.Name,
		Description: fm.Description,
		Triggers:    fm.Triggers,
		UseCount:    fm.UseCount,
		LastUsedAt:  fm.LastUsedAt,
		AutoCreated: fm.AutoCreated,
		Path:        path,
	}, true
}

// RecordUse increments use_count and updates last_used_at in a SKILL.md's YAML frontmatter.
func RecordUse(skillPath string) error {
	raw, err := os.ReadFile(skillPath)
	if err != nil {
		return err
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return nil
	}
	rest := text[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return nil
	}
	var fm frontmatter
	if err := yaml.Unmarshal([]byte(rest[:end]), &fm); err != nil {
		return err
	}
	fm.UseCount++
	fm.LastUsedAt = time.Now().Format("2006-01-02")

	fmBytes, err := yaml.Marshal(&fm)
	if err != nil {
		return err
	}
	body := rest[end+4:]
	updated := "---\n" + strings.TrimSpace(string(fmBytes)) + "\n---" + body
	return os.WriteFile(skillPath, []byte(updated), 0o644)
}

// PruneStale moves auto-created skills with use_count == 0 older than maxAgeDays into _archived/.
func PruneStale(userSkillsDir string, maxAgeDays int) int {
	if userSkillsDir == "" || maxAgeDays <= 0 {
		return 0
	}
	entries, err := os.ReadDir(userSkillsDir)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-time.Duration(maxAgeDays) * 24 * time.Hour)
	archived := 0
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		dir := filepath.Join(userSkillsDir, e.Name())
		skPath := filepath.Join(dir, "SKILL.md")
		sk, ok := parseSkillFile(skPath)
		if !ok || !sk.AutoCreated || sk.UseCount > 0 {
			continue
		}
		info, err := os.Stat(skPath)
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		archDir := filepath.Join(userSkillsDir, "_archived")
		if os.MkdirAll(archDir, 0o755) == nil {
			if os.Rename(dir, filepath.Join(archDir, e.Name())) == nil {
				archived++
			}
		}
	}
	return archived
}

// FormatIndex renders a compact progressive-disclosure skill list for the system prompt.
// Only UserOwned skills (~/.pigo/skills) are injected directly; shared SkillLibrary skills
// are summarized in one line and retrieved on demand via skill_search.
func FormatIndex(skills []Skill) string {
	if len(skills) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## Available Skills (use read_file on the path when a task matches)\n")
	sharedCount := 0
	for _, s := range skills {
		if !s.UserOwned {
			sharedCount++
			continue
		}
		desc := s.Description
		if len(desc) > 130 {
			desc = desc[:127] + "..."
		}
		trig := ""
		if len(s.Triggers) > 0 {
			trig = fmt.Sprintf(" (触发: %s)", strings.Join(s.Triggers, ", "))
		}
		sb.WriteString(fmt.Sprintf("- [个人] %s (`%s`): %s%s\n", s.Name, s.Path, desc, trig))
	}
	if sharedCount > 0 {
		sb.WriteString(fmt.Sprintf("> 另有 %d 个共享技能库技能（SkillLibrary），需要专项参考时请调用 `skill_search(query)` 按需检索。\n", sharedCount))
	}
	return strings.TrimSpace(sb.String())
}

// Search ranks skills by case-insensitive keyword match across Name, Description, Triggers, and Path.
func Search(all []Skill, query string, limit int) []Skill {
	if limit <= 0 {
		limit = 6
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	tokens := strings.Fields(q)
	type scored struct {
		sk    Skill
		score int
	}
	var matches []scored
	for _, s := range all {
		nameL := strings.ToLower(s.Name)
		descL := strings.ToLower(s.Description)
		pathL := strings.ToLower(s.Path)
		trigL := strings.ToLower(strings.Join(s.Triggers, " "))
		sc := 0
		if strings.Contains(nameL, q) {
			sc += 10
		}
		if strings.Contains(trigL, q) {
			sc += 8
		}
		if strings.Contains(descL, q) {
			sc += 5
		}
		for _, tok := range tokens {
			if tok == "" {
				continue
			}
			if strings.Contains(nameL, tok) {
				sc += 4
			}
			if strings.Contains(trigL, tok) {
				sc += 3
			}
			if strings.Contains(descL, tok) {
				sc += 2
			}
			if strings.Contains(pathL, tok) {
				sc += 1
			}
		}
		if sc > 0 {
			if s.UserOwned {
				sc += 1
			}
			matches = append(matches, scored{sk: s, score: sc})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].sk.Name < matches[j].sk.Name
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]Skill, len(matches))
	for i, m := range matches {
		out[i] = m.sk
	}
	return out
}
