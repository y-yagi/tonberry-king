package main

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestParseFrontmatter(t *testing.T) {
	name, desc := parseFrontmatter("---\nname: foo\ndescription: >\n  line one\n  line two\nother: x\n---\nbody")
	if name != "foo" || desc != "line one line two" {
		t.Errorf("got %q %q", name, desc)
	}
	name, desc = parseFrontmatter("---\ndescription: \"quoted: text\"\n---\n")
	if name != "" || desc != "quoted: text" {
		t.Errorf("got %q %q", name, desc)
	}
	if n, d := parseFrontmatter("no frontmatter"); n != "" || d != "" {
		t.Errorf("got %q %q", n, d)
	}
}

func TestListSkills(t *testing.T) {
	home := t.TempDir()
	proj := filepath.Join(home, "src", "app")
	write(t, filepath.Join(home, ".claude/skills/alpha/SKILL.md"), "---\nname: alpha\ndescription: user skill\n---\n")
	write(t, filepath.Join(home, ".claude/commands/team/deploy.md"), "---\ndescription: deploy it\n---\n")
	write(t, filepath.Join(proj, ".claude/skills/beta/SKILL.md"), "---\ndescription: project skill\n---\n")
	plug := filepath.Join(home, "plug")
	write(t, filepath.Join(plug, "skills/gamma/SKILL.md"), "---\nname: gamma\ndescription: plugin skill\n---\n")
	write(t, filepath.Join(home, ".claude/plugins/installed_plugins.json"),
		`{"plugins":{"cool@market":[{"installPath":"`+plug+`"}]}}`)

	got := map[string]Skill{}
	for _, s := range listSkills(home, proj) {
		if s.Source == "builtin" {
			continue
		}
		got[s.Name] = s
	}
	want := map[string]string{"alpha": "user", "team:deploy": "user", "beta": "project", "cool:gamma": "plugin"}
	for name, src := range want {
		if got[name].Source != src {
			t.Errorf("%s: got %+v, want source %s", name, got[name], src)
		}
	}
	if got["beta"].Description != "project skill" {
		t.Errorf("beta description: %q", got["beta"].Description)
	}
	if len(got) != len(want) {
		t.Errorf("got %d skills, want %d: %v", len(got), len(want), got)
	}
}

func TestListSkillsIncludesBuiltin(t *testing.T) {
	for _, s := range listSkills(t.TempDir(), "") {
		if s.Name == "code-review" && s.Source == "builtin" {
			return
		}
	}
	t.Error("code-review not listed")
}
