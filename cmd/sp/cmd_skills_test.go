package main

import (
	"bytes"
	"encoding/json"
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

func mkdirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

var theSkill = string(markedSkill(safepitSkill))

func TestSkillsInstallForTheAgentsThatAreThere(t *testing.T) {
	home := setupTestHome(t)
	_, _, err := runCLI(t, "", func() error { return cmdSkills([]string{"install", "-y"}) })
	if err == nil || !strings.Contains(err.Error(), "--dir") {
		t.Fatalf("no agent: %v", err)
	}
	mkdirs(t, filepath.Join(home, ".claude"), filepath.Join(home, ".gemini"))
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
	for _, p := range []string{claude, gemini, filepath.Join(home, ".agents/skills/safepit/SKILL.md")} {
		if skillAt(t, p) != theSkill {
			t.Errorf("%s differs", p)
		}
	}

	// Again: only what differs is written.
	if err := os.WriteFile(gemini, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, errOut, err = runCLI(t, "", func() error { return cmdSkills([]string{"install", "-y"}) })
	if err != nil || !strings.Contains(errOut, "up to date: "+claude) || !strings.Contains(errOut, "replace, with what was changed in it: "+gemini) || skillAt(t, gemini) != theSkill {
		t.Fatalf("%v %q", err, errOut)
	}
}

// Codex, Cursor and Gemini CLI read the same folder, which none of them makes.
func TestSkillsForEachAgent(t *testing.T) {
	for dir, want := range map[string][]string{
		".claude": {".claude/skills"}, ".agents": {".agents/skills"}, ".codex": {".agents/skills"}, ".cursor": {".agents/skills"},
		".gemini": {".agents/skills", ".gemini/config/skills"}, "elsewhere": {"elsewhere/skills"}, "codex-home": {".agents/skills"}, ".ssh": nil,
	} {
		t.Run(dir, func(t *testing.T) {
			home := setupTestHome(t)
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			t.Setenv("CODEX_HOME", "")
			mkdirs(t, filepath.Join(home, dir))
			switch dir {
			case "elsewhere":
				t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, dir))
			case "codex-home":
				t.Setenv("CODEX_HOME", filepath.Join(home, dir))
			}
			_, errOut, err := runCLI(t, "", func() error { return cmdSkills([]string{"install", "--auto"}) })
			if err != nil || (want == nil) != strings.Contains(errOut, "no coding agent here yet") {
				t.Fatalf("%v %q", err, errOut)
			}
			got, _ := filepath.Glob(filepath.Join(home, "*", "skills", "safepit", "SKILL.md"))
			more, _ := filepath.Glob(filepath.Join(home, "*", "config", "skills", "safepit", "SKILL.md"))
			if got = append(got, more...); len(got) != len(want) {
				t.Fatalf("wrote %q, want %q", got, want)
			}
			for _, d := range want {
				if skillAt(t, filepath.Join(home, d, "safepit", "SKILL.md")) != theSkill {
					t.Errorf("%s differs", d)
				}
			}
		})
	}
}

// What sp wrote, this or an earlier one, it may replace without a question. What
// somebody made of it stays.
func TestSkillsNobodyAskedForKeepWhatWasChanged(t *testing.T) {
	old := string(markedSkill([]byte("the text of another version\n")))
	for name, tc := range map[string]struct {
		has     string
		replace bool
	}{
		"of another version":    {old, true},
		"of this source":        {string(safepitSkill), true},
		"this one":              {theSkill, true},
		"changed":               {strings.Replace(old, "the text", "my text", 1), false},
		"with a line after it":  {old + "My own rule.\n", false},
		"this one, changed":     {strings.Replace(theSkill, "Never", "Always", 1), false},
		"without the last line": {"the text of another version\n", false},
		"their own":             {"---\nname: safepit\n---\n", false},
		"empty":                 {"", false},
	} {
		for _, args := range [][]string{{"install", "--auto"}, {"update"}} {
			home := setupTestHome(t)
			file := filepath.Join(home, ".claude/skills/safepit/SKILL.md")
			mkdirs(t, filepath.Dir(file))
			if err := os.WriteFile(file, []byte(tc.has), 0o644); err != nil {
				t.Fatal(err)
			}
			_, errOut, err := runCLI(t, "", func() error { return cmdSkills(args) })
			want := tc.has
			if tc.replace {
				want = theSkill
			}
			if err != nil || skillAt(t, file) != want || strings.Contains(errOut, "kept: "+file) == tc.replace {
				t.Errorf("%s, %v: %v %q", name, args, err, errOut)
			}
		}
	}
}

// The two texts of the releases before the mark.
func TestSkillsOfEarlierReleases(t *testing.T) {
	if len(unmarkedSkills) != 2 {
		t.Fatalf("%d texts: a new one has its mark, and doesn't belong there", len(unmarkedSkills))
	}
	defer func(was []string) { unmarkedSkills = was }(unmarkedSkills)
	unmarkedSkills = []string{skillSum([]byte("old text"))}
	if !ownSkill([]byte("old text")) || ownSkill([]byte("old text, changed")) {
		t.Fatal("a text of before is not told from a changed one")
	}
}

func TestSkillsUpdateOnlyWhatIsThere(t *testing.T) {
	home := setupTestHome(t)
	mkdirs(t, filepath.Join(home, ".claude"), filepath.Join(home, ".codex"))
	out, errOut, err := runCLI(t, "", func() error { return cmdSkills([]string{"update"}) })
	if err != nil || out+errOut != "" {
		t.Fatalf("%v %q %q", err, out, errOut)
	}
	if got, _ := filepath.Glob(filepath.Join(home, ".*", "skills")); len(got) != 0 {
		t.Fatalf("installed %v", got)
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
	if skillAt(t, filepath.Join(dir, "safepit", "SKILL.md")) != theSkill {
		t.Error("another text")
	}
	if left, _ := os.ReadDir(filepath.Join(home, ".claude")); len(left) != 0 {
		t.Errorf("also written in the home: %v", left)
	}
	for _, args := range [][]string{{}, {"remove"}, {"install", "x"}, {"update", "x"}} {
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
	for _, want := range []string{"sp create", "sp exec", "sp cp", "sp resize", "sp firewall", "sp jobs", "sp logs", "sp preview", "sp status", "sp whoami", "`request_access`", "`job`", "`edit_file`", "Never approve", "sp templates", "`125`", "/llms.txt",
		"--revert-after", "`resize_sandbox`", "`revert_after_sec`", "`list_sandboxes`", "$SAFEPIT_SANDBOX_ID", "/workspace/.safepit/resize-request.json", "SAFEPIT_RESIZE_REQUEST {", "`oom_kills`", "gVisor"} {
		if !bytes.Contains(safepitSkill, []byte(want)) {
			t.Errorf("no %s", want)
		}
	}
}

// An agent reads from the top: sp comes first, then when to use MCP.
func TestSkillSaysFirstThingsFirst(t *testing.T) {
	last := -1
	for _, title := range []string{"## The usual way", "## Servers and long commands", "## Network", "## Size", "## `sp` or the MCP tools", "## Inside a sandbox"} {
		at := bytes.Index(safepitSkill, []byte("\n"+title))
		if at <= last {
			t.Errorf("%s is missing or too early", title)
		}
		last = at
	}
	for _, m := range regexp.MustCompile(`SAFEPIT_RESIZE_REQUEST (\{"[^\n]*\})`).FindAllSubmatch(safepitSkill, -1) {
		var req struct {
			VCPUs     int    `json:"vcpus"`
			MemoryMiB int    `json:"memory_mib"`
			Reason    string `json:"reason"`
		}
		if err := json.Unmarshal(m[1], &req); err != nil || req.VCPUs == 0 || req.MemoryMiB == 0 || req.Reason == "" {
			t.Errorf("%s: %+v, %v", m[0], req, err)
		}
	}
}
