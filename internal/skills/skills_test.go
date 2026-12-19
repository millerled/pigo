package skills

import (
	"strings"
	"testing"
)

func TestFormatIndexSlimAndSearch(t *testing.T) {
	all := []Skill{
		{Name: "my-local", Description: "Personal workflow", UserOwned: true, Path: `C:\u\skills\my-local\SKILL.md`, Triggers: []string{"本地"}},
		{Name: "shared-docker", Description: "Docker compose helper", UserOwned: false, Path: `C:\lib\docker\SKILL.md`, Triggers: []string{"容器"}},
		{Name: "shared-rdkit", Description: "Chemistry RDKit toolkit", UserOwned: false, Path: `C:\lib\rdkit\SKILL.md`},
	}

	idx := FormatIndex(all)
	if !strings.Contains(idx, "my-local") {
		t.Fatalf("expected user-owned skill in index, got:\n%s", idx)
	}
	if strings.Contains(idx, "shared-docker") || strings.Contains(idx, "shared-rdkit") {
		t.Fatalf("shared skills should not bloat FormatIndex, got:\n%s", idx)
	}
	if !strings.Contains(idx, "2 个共享技能库技能") || !strings.Contains(idx, "skill_search") {
		t.Fatalf("expected shared count hint, got:\n%s", idx)
	}

	hits := Search(all, "docker", 5)
	if len(hits) != 1 || hits[0].Name != "shared-docker" {
		t.Fatalf("expected shared-docker match, got %+v", hits)
	}
}
