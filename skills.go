package main

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Skill is a slash command a Claude Code session can run: a skill
// (SKILL.md) or a custom command (commands/*.md).
type Skill struct {
	Name        string `json:"name"` // what follows "/", e.g. "simplify" or "crit:crit"
	Description string `json:"description"`
	Source      string `json:"source"` // user, project or plugin
}

// parseFrontmatter reads name and description from the YAML frontmatter of a
// markdown file. Only the small subset used by skills is understood: plain or
// quoted scalars and folded/literal blocks (> and |).
func parseFrontmatter(text string) (name, desc string) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return "", ""
	}
	for i := 1; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "---" {
			break
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok || key != strings.TrimSpace(key) || key == "" {
			continue
		}
		val = strings.TrimSpace(val)
		if val != "" && strings.Trim(val, ">|-+") == "" {
			var parts []string
			for i+1 < len(lines) && (strings.HasPrefix(lines[i+1], " ") || strings.HasPrefix(lines[i+1], "\t") || strings.TrimSpace(lines[i+1]) == "") {
				if strings.TrimSpace(lines[i+1]) == "---" {
					break
				}
				i++
				if t := strings.TrimSpace(lines[i]); t != "" {
					parts = append(parts, t)
				}
			}
			val = strings.Join(parts, " ")
		} else {
			val = strings.Trim(val, `"'`)
		}
		switch key {
		case "name":
			name = val
		case "description":
			desc = val
		}
	}
	return name, desc
}

func readSkill(path, fallbackName, prefix, source string) (Skill, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Skill{}, false
	}
	name, desc := parseFrontmatter(string(b))
	if name == "" {
		name = fallbackName
	}
	return Skill{Name: prefix + name, Description: desc, Source: source}, true
}

// scanSkillDir collects <dir>/<name>/SKILL.md entries.
func scanSkillDir(dir, prefix, source string) []Skill {
	var out []Skill
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if s, ok := readSkill(filepath.Join(dir, e.Name(), "SKILL.md"), e.Name(), prefix, source); ok {
			out = append(out, s)
		}
	}
	return out
}

// scanCommandDir collects <dir>/**/*.md; a subdirectory becomes a "sub:" namespace.
func scanCommandDir(dir, prefix, source string) []Skill {
	var out []Skill
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		name := strings.ReplaceAll(strings.TrimSuffix(rel, ".md"), string(filepath.Separator), ":")
		if s, ok := readSkill(path, name, prefix, source); ok {
			// Commands are named by file path, not by frontmatter.
			s.Name = prefix + name
			out = append(out, s)
		}
		return nil
	})
	return out
}

func scanClaudeDir(claudeDir, prefix, source string) []Skill {
	return append(scanSkillDir(filepath.Join(claudeDir, "skills"), prefix, source),
		scanCommandDir(filepath.Join(claudeDir, "commands"), prefix, source)...)
}

// listSkills gathers the user's, the project's and the installed plugins'
// skills and commands for a session working in cwd.
func listSkills(home, cwd string) []Skill {
	var out []Skill
	out = append(out, scanClaudeDir(filepath.Join(home, ".claude"), "", "user")...)

	// Project skills: cwd and its parents, up to (not including) the home directory.
	for dir := filepath.Clean(cwd); cwd != "" && filepath.IsAbs(dir) && dir != home && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		out = append(out, scanClaudeDir(filepath.Join(dir, ".claude"), "", "project")...)
	}

	var installed struct {
		Plugins map[string][]struct {
			InstallPath string `json:"installPath"`
		} `json:"plugins"`
	}
	if b, err := os.ReadFile(filepath.Join(home, ".claude", "plugins", "installed_plugins.json")); err == nil && json.Unmarshal(b, &installed) == nil {
		for key, entries := range installed.Plugins {
			if len(entries) == 0 {
				continue
			}
			plugin, _, _ := strings.Cut(key, "@")
			root := entries[len(entries)-1].InstallPath
			out = append(out, scanClaudeDir(root, plugin+":", "plugin")...)
		}
	}

	seen := map[string]bool{}
	uniq := out[:0]
	for _, s := range out {
		if !seen[s.Name] {
			seen[s.Name] = true
			uniq = append(uniq, s)
		}
	}
	sort.Slice(uniq, func(i, j int) bool { return uniq[i].Name < uniq[j].Name })
	return uniq
}

func (c *controller) handleSkills(w http.ResponseWriter, r *http.Request) {
	sess, ok := c.target(w, r)
	if !ok {
		return
	}
	home, _ := os.UserHomeDir()
	skills := listSkills(home, sess.Cwd)
	if skills == nil {
		skills = []Skill{}
	}
	writeJSON(w, http.StatusOK, skills)
}
