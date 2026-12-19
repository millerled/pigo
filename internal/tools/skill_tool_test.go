package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/millerled/pigo/internal/skills"
)

func TestSkillManageAndHygiene(t *testing.T) {
	skDir := t.TempDir()
	changed := 0
	tool := &SkillManageTool{
		UserSkillsDir: skDir,
		OnChange:      func() { changed++ },
	}
	ctx := context.Background()

	// Create
	cArgs, _ := json.Marshal(map[string]any{
		"action":       "create",
		"name":         "deploy-car",
		"description":  "Deploy 5G car script",
		"triggers":     []string{"部署小车"},
		"content":      "## Steps\n1. Check files",
		"auto_created": true,
	})
	out, err := tool.Execute(ctx, cArgs)
	if err != nil || !strings.Contains(out, "Created skill") || changed != 1 {
		t.Fatalf("create failed: err=%v out=%s", err, out)
	}

	// Patch
	pArgs, _ := json.Marshal(map[string]any{
		"action":   "patch",
		"name":     "deploy-car",
		"old_text": "1. Check files",
		"new_text": "1. Read filenames only",
	})
	if _, err := tool.Execute(ctx, pArgs); err != nil {
		t.Fatalf("patch failed: %v", err)
	}

	// RecordUse
	skPath := filepath.Join(skDir, "deploy-car", "SKILL.md")
	if err := skills.RecordUse(skPath); err != nil {
		t.Fatalf("RecordUse: %v", err)
	}
	found := skills.Discover([]string{skDir})
	if len(found) != 1 || found[0].UseCount != 1 || !found[0].UserOwned {
		t.Fatalf("unexpected discovered skill: %+v", found)
	}

	// Create an old unused auto-skill and verify PruneStale archives it
	unusedArgs, _ := json.Marshal(map[string]any{
		"action":       "create",
		"name":         "stale-skill",
		"description":  "Unused",
		"content":      "body",
		"auto_created": true,
	})
	if _, err := tool.Execute(ctx, unusedArgs); err != nil {
		t.Fatalf("create stale failed: %v", err)
	}
	stalePath := filepath.Join(skDir, "stale-skill", "SKILL.md")
	oldTime := time.Now().Add(-40 * 24 * time.Hour)
	_ = os.Chtimes(stalePath, oldTime, oldTime)

	if n := skills.PruneStale(skDir, 30); n != 1 {
		t.Fatalf("expected 1 pruned skill, got %d", n)
	}
	if len(skills.Discover([]string{skDir})) != 1 {
		t.Fatalf("expected only 1 active skill remaining")
	}
}
