package main

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The skills that tonberry-king brings along, one directory each.
//
//go:embed skills
var skillFS embed.FS

const verificationSkill = "create-verification-skill"

// runInstallSkill implements `tonberry-king install-skill <name> [-force]`.
func runInstallSkill(args []string, out io.Writer) error {
	force := false
	args = slices.DeleteFunc(slices.Clone(args), func(a string) bool {
		f := a == "-force" || a == "--force"
		force = force || f
		return f
	})
	if len(args) != 1 {
		return errors.New("usage: tonberry-king install-skill handoff|" + verificationSkill + " [-force]")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path, err := installSkill(home, args[0], exe, force)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, path)
	return nil
}

// installSkill writes an embedded skill to ~/.claude/skills/<name> and returns
// the path of its SKILL.md. It never writes through a symlink and keeps
// differing files unless force is set; then nothing is written at all.
func installSkill(home, name, exe string, force bool) (string, error) {
	// The name is compared, not used as a path, so that it cannot point elsewhere.
	known, err := skillFS.ReadDir("skills")
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(known, func(e fs.DirEntry) bool { return e.Name() == name }) {
		return "", fmt.Errorf("unknown skill: %s", name)
	}
	if unsafeName.MatchString(strings.NewReplacer("/", "", ".", "").Replace(exe)) {
		exe = shellQuote(exe)
	}
	dir := filepath.Join(home, ".claude", "skills", name)
	if err := notSymlink(dir); err != nil {
		return "", err
	}
	files, err := skillFS.ReadDir("skills/" + name)
	if err != nil {
		return "", err
	}
	texts := map[string]string{}
	for _, f := range files {
		b, err := skillFS.ReadFile("skills/" + name + "/" + f.Name())
		if err != nil {
			return "", err
		}
		path, text := filepath.Join(dir, f.Name()), strings.ReplaceAll(string(b), "{{exe}}", exe)
		if err := notSymlink(path); err != nil {
			return "", err
		}
		if old, err := os.ReadFile(path); err == nil && string(old) != text && !force {
			return "", fmt.Errorf("%s already exists and differs; use -force to overwrite", path)
		}
		texts[path] = text
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	for path, text := range texts {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, "SKILL.md"), nil
}

func notSymlink(path string) error {
	if st, err := os.Lstat(path); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink; remove it first", path)
	}
	return nil
}
