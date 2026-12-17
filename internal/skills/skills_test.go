package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSkill(t *testing.T, workspace, dir, content string) {
	t.Helper()

	skillDir := filepath.Join(workspace, "skills", dir)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("MkdirAll error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile error = %v", err)
	}
}

func TestLoadAll_NoDirectory(t *testing.T) {
	got, err := LoadAll(t.TempDir())
	if err != nil {
		t.Fatalf("LoadAll() error = %v", err)
	}
	if len(got) != 0 {
		t.Errorf("LoadAll() = %v, want empty", got)
	}
}

func TestLoadAll_ParsesFrontmatter(t *testing.T) {
	workspace := t.TempDir()
	writeSkill(t, workspace, "deploy", "---\ndescription: Deploy the app\ntriggers: [deploy, ship]\n---\n\n# Deploy\n\nDo the thing.\n")

	got, err := LoadAll(workspace)
	if err != nil {
		t.Fatalf("LoadAll() error = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("LoadAll() = %d skills, want 1", len(got))
	}
	if got[0].Name != "deploy" {
		t.Errorf("Name = %q, want %q", got[0].Name, "deploy")
	}
	if got[0].Description != "Deploy the app" {
		t.Errorf("Description = %q, want %q", got[0].Description, "Deploy the app")
	}
	if len(got[0].Triggers) != 2 || got[0].Triggers[0] != "deploy" || got[0].Triggers[1] != "ship" {
		t.Errorf("Triggers = %v, want [deploy ship]", got[0].Triggers)
	}
}

func TestLoadAll_SkipsIncompleteDirs(t *testing.T) {
	workspace := t.TempDir()
	writeSkill(t, workspace, "real", "no frontmatter here\n")
	if err := os.MkdirAll(filepath.Join(workspace, "skills", "empty"), 0o755); err != nil {
		t.Fatalf("MkdirAll error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "skills", "stray.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile error = %v", err)
	}

	got, err := LoadAll(workspace)
	if err != nil {
		t.Fatalf("LoadAll() error = %v", err)
	}
	if len(got) != 1 || got[0].Name != "real" {
		t.Fatalf("LoadAll() = %+v, want only the 'real' skill", got)
	}
	if got[0].Description != "" {
		t.Errorf("Description = %q, want empty without frontmatter", got[0].Description)
	}
}

func TestSaveAndDelete(t *testing.T) {
	workspace := t.TempDir()
	skill := Skill{Name: "saved", Description: "d", Content: "body"}

	if err := Save(skill, workspace); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	got, err := LoadAll(workspace)
	if err != nil {
		t.Fatalf("LoadAll() error = %v", err)
	}
	if len(got) != 1 || got[0].Name != "saved" || got[0].Content != "body" {
		t.Fatalf("LoadAll() after Save = %+v", got)
	}

	if err := Delete("saved", workspace); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	got, err = LoadAll(workspace)
	if err != nil {
		t.Fatalf("LoadAll() error = %v", err)
	}
	if len(got) != 0 {
		t.Errorf("LoadAll() after Delete = %v, want empty", got)
	}

	if err := Delete("missing", workspace); err != nil {
		t.Errorf("Delete() on missing skill error = %v, want nil", err)
	}
}

func TestFormatPromptSummary(t *testing.T) {
	if got := FormatPromptSummary(nil); got != "" {
		t.Errorf("FormatPromptSummary(nil) = %q, want empty", got)
	}

	summary := FormatPromptSummary([]Skill{
		{Name: "a", Description: "da", Triggers: []string{"t1", "t2"}},
		{Name: "b", Description: "db"},
	})
	for _, want := range []string{"## Available Skills", "- **a**: da (triggers: t1, t2)", "- **b**: db"} {
		if !strings.Contains(summary, want) {
			t.Errorf("FormatPromptSummary() missing %q; got %q", want, summary)
		}
	}
}

func TestMatchTriggers(t *testing.T) {
	skills := []Skill{
		{Name: "deploy", Triggers: []string{"Deploy", "ship"}},
		{Name: "lint", Triggers: []string{"lint"}},
	}

	got := MatchTriggers(skills, "please DEPLOY the app")
	if len(got) != 1 || got[0].Name != "deploy" {
		t.Errorf("MatchTriggers() = %+v, want only deploy", got)
	}
	if got := MatchTriggers(skills, "nothing here"); len(got) != 0 {
		t.Errorf("MatchTriggers() = %+v, want empty", got)
	}
}
