package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func skillAt(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSkillsInstallForTheAgentsThatAreThere(t *testing.T) {
	home := setupTestHome(t)
	_, _, err := runCLI(t, "", func() error { return cmdSkills([]string{"install", "-y"}) })
	if err == nil || !strings.Contains(err.Error(), "--dir") {
		t.Fatalf("no agent: %v", err)
	}
	for _, dir := range []string{".claude", ".gemini"} {
		if err := os.Mkdir(filepath.Join(home, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	claude, gemini := filepath.Join(home, ".claude/skills/safepit/SKILL.md"), filepath.Join(home, ".gemini/config/skills/safepit/SKILL.md")

	// Nothing is written without a yes.
	_, errOut, err := runCLI(t, "n\n", func() error { return cmdSkills([]string{"install"}) })
	if err == nil || !strings.Contains(errOut, "create: "+claude) {
		t.Fatalf("a no: %v %q", err, errOut)
	}
	if _, err := os.Stat(claude); !os.IsNotExist(err) {
		t.Fatalf("written all the same: %v", err)
	}
	if _, _, err := runCLI(t, "y\n", func() error { return cmdSkills([]string{"install"}) }); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{claude, gemini} {
		if skillAt(t, p) != string(safepitSkill) {
			t.Errorf("%s differs", p)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".agents")); !os.IsNotExist(err) {
		t.Errorf("a folder for an agent that isn't there: %v", err)
	}

	// Again: only what differs is written.
	if err := os.WriteFile(gemini, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, errOut, err = runCLI(t, "", func() error { return cmdSkills([]string{"install", "-y"}) })
	if err != nil || !strings.Contains(errOut, "up to date: "+claude) || !strings.Contains(errOut, "replace: "+gemini) || skillAt(t, gemini) != string(safepitSkill) {
		t.Fatalf("%v %q", err, errOut)
	}
}

func TestSkillsInstallInAFolder(t *testing.T) {
	home := setupTestHome(t)
	if err := os.Mkdir(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "new", "skills")
	if _, _, err := runCLI(t, "", func() error { return cmdSkills([]string{"install", "-y", "--dir", dir}) }); err != nil {
		t.Fatal(err)
	}
	if skillAt(t, filepath.Join(dir, "safepit", "SKILL.md")) != string(safepitSkill) {
		t.Error("another text")
	}
	if left, _ := os.ReadDir(filepath.Join(home, ".claude")); len(left) != 0 {
		t.Errorf("also written in the home: %v", left)
	}
	for _, args := range [][]string{{}, {"remove"}, {"install", "x"}} {
		if err := cmdSkills(args); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

// Agents choose a skill by its name and description, and need the frontmatter
// in their format.
func TestSkillHasItsFrontmatter(t *testing.T) {
	m := regexp.MustCompile(`(?s)\A---\nname: safepit\ndescription: ([^\n]+)\n---\n\n# `).FindSubmatch(safepitSkill)
	if m == nil || len(m[1]) > 1024 || bytes.Contains(m[1], []byte(": ")) {
		t.Fatalf("frontmatter: %.300s", safepitSkill)
	}
	for _, want := range []string{"sp create", "sp exec", "sp cp", "sp resize", "sp firewall", "sp jobs", "sp logs", "sp preview", "sp status", "sp whoami", "`request_access`", "`job`", "`edit_file`", "Never approve", "sp templates", "`125`", "/llms.txt"} {
		if !bytes.Contains(safepitSkill, []byte(want)) {
			t.Errorf("no %s", want)
		}
	}
}
