package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallVerificationSkill(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var out bytes.Buffer
	if err := runInstallSkill([]string{verificationSkill}, &out); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".claude", "skills", verificationSkill)
	if got := strings.TrimSpace(out.String()); got != filepath.Join(dir, "SKILL.md") {
		t.Fatalf("printed %q", got)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if name, desc := parseFrontmatter(string(b)); name != verificationSkill || desc == "" {
		t.Fatalf("frontmatter: %q %q", name, desc)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "LICENSE")); !strings.Contains(string(b), "Lauren Tan") {
		t.Fatal("installed without its license")
	}

	// A differing file stops the whole installation.
	os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("mine"), 0o644)
	os.Remove(filepath.Join(dir, "LICENSE"))
	if err := runInstallSkill([]string{verificationSkill}, &out); err == nil {
		t.Fatal("overwrote a modified skill")
	}
	if _, err := os.Stat(filepath.Join(dir, "LICENSE")); err == nil {
		t.Fatal("installed half of the skill")
	}
	if err := runInstallSkill([]string{"-force", verificationSkill}, &out); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"", "..", "nope", "../agents"} {
		if err := runInstallSkill([]string{name}, &out); err == nil {
			t.Fatalf("installed %q", name)
		}
	}
}

// The agents of a project get the guide without an installed skill or a server.
func TestAgentVerificationGuide(t *testing.T) {
	t.Setenv("TONBERRY_AGENT_TOKEN", "x")
	t.Setenv("TONBERRY_ADDR", "127.0.0.1:1")
	var out bytes.Buffer
	if err := runAgent([]string{"verification-guide"}, strings.NewReader(""), &out); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.HasPrefix(s, "---\nname: "+verificationSkill+"\n") || !strings.Contains(s, "## 4. Prove it") {
		t.Fatalf("got %q", truncate(s, 200))
	}
}
