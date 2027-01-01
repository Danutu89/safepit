package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// safepitSkill teaches a coding agent to use sp.
//
//go:embed skill/SKILL.md
var safepitSkill []byte

const skillsUsage = "usage: sp skills install [-y] [--dir PATH]\n       sp skills update"

// The skill is written with a last line that has the sum of the rest, so that a
// later sp knows what it may replace: its own text, and not what somebody made of
// it. Agents don't see a comment as an instruction.
const (
	skillMarkStart = "\n<!-- Installed by sp, which updates it unless you change it. sha256:"
	skillMarkEnd   = " -->\n"
)

// unmarkedSkills are the sums of the texts from before that line, up to
// v0.1.0-rc16. None is added: later ones have it.
var unmarkedSkills = []string{
	"2ec5f3220be4bc9238586803b3d9798d190c0ad24d3bef335f3ef60947d89254",
	"82afcb274916a4646b387cc1e78b8f1893b1199a4ef96f24c40b9557bb4ff72a",
}

func skillSum(text []byte) string {
	sum := sha256.Sum256(text)
	return hex.EncodeToString(sum[:])
}

// markedSkill is the file that is written.
func markedSkill(text []byte) []byte {
	return slices.Concat(text, []byte(skillMarkStart+skillSum(text)+skillMarkEnd))
}

// ownSkill reports whether a skill file is as some sp wrote it.
func ownSkill(file []byte) bool {
	if bytes.Equal(file, safepitSkill) { // copied from the source, as into the templates
		return true
	}
	if i := bytes.LastIndex(file, []byte(skillMarkStart)); i >= 0 {
		return string(file[i:]) == skillMarkStart+skillSum(file[:i])+skillMarkEnd
	}
	return slices.Contains(unmarkedSkills, skillSum(file))
}

// A skillHome is a folder with skills, and the folders of the agents that read it:
// it is used when one of them is there.
type skillHome struct {
	skills string
	agents []string
}

// skillHomes are those of the user. ~/.agents is what Codex, Cursor and Gemini
// CLI share.
func skillHomes() ([]skillHome, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	in := func(name string) string { return filepath.Join(home, name) }
	claude := cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), in(".claude"))
	return []skillHome{
		{filepath.Join(claude, "skills"), []string{claude}},
		{in(".agents/skills"), []string{in(".agents"), cmp.Or(os.Getenv("CODEX_HOME"), in(".codex")), in(".cursor"), in(".gemini")}},
		{in(".gemini/config/skills"), []string{in(".gemini")}},
	}, nil
}

func (h skillHome) file() string { return filepath.Join(h.skills, "safepit", "SKILL.md") }

func cmdSkills(args []string) error {
	if len(args) == 0 {
		return errors.New(skillsUsage)
	}
	switch args[0] {
	case "install":
		return skillsInstall(args[1:])
	case "update":
		return skillsUpdate(args[1:])
	case "-h", "-help", "--help", "help":
		fmt.Fprintln(cliErr, skillsUsage)
		return nil
	}
	return fmt.Errorf("skills: unknown command %q\n%s", args[0], skillsUsage)
}

func skillsInstall(args []string) error {
	fs := cliFlagSet("skills install")
	yes := fs.Bool("y", false, "do not ask first")
	auto := fs.Bool("auto", false, "as an installer: do not ask, leave a skill that you changed as it is, and do nothing without a coding agent")
	dir := fs.String("dir", "", "install into this skills folder only, as `PATH`/safepit/SKILL.md")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, skillsUsage)
		fmt.Fprintln(cliErr, "Writes a skill that teaches coding agents to use sp, for those that have a folder in")
		fmt.Fprintln(cliErr, "your home: ~/.claude, or ~/.agents, ~/.codex, ~/.cursor and ~/.gemini. The installer of")
		fmt.Fprintln(cliErr, "sp does that too, and sp upgrade updates it.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	var targets []string
	if *dir != "" {
		targets = []string{skillHome{skills: *dir}.file()}
	} else {
		homes, err := skillHomes()
		if err != nil {
			return err
		}
		for _, h := range homes {
			if slices.ContainsFunc(h.agents, isDir) {
				targets = append(targets, h.file())
			}
		}
		if len(targets) == 0 && *auto {
			fmt.Fprintln(cliErr, "no coding agent here yet; to teach one to use sp later: sp skills install")
			return nil
		}
		if len(targets) == 0 {
			return errors.New("no coding agent has a folder in your home (~/.claude, ~/.agents, ~/.codex, ~/.cursor, ~/.gemini): give its skills folder with --dir")
		}
	}
	if *auto {
		return putSkill(targets)
	}
	return installSkill(targets, *yes)
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// skillsUpdate writes the skill of this sp where an earlier one wrote its own.
func skillsUpdate(args []string) error {
	fs := cliFlagSet("skills update")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, skillsUsage)
		fmt.Fprintln(cliErr, "Updates the skill where sp installed it, and leaves one that you changed as it is.")
		fmt.Fprintln(cliErr, "sp upgrade does that by itself.")
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	homes, err := skillHomes()
	if err != nil {
		return err
	}
	var targets []string
	for _, h := range homes {
		if _, err := os.Stat(h.file()); err == nil {
			targets = append(targets, h.file())
		}
	}
	return putSkill(targets)
}

// putSkill writes the skill without a question, but never over the work of
// somebody else. One file that can't be written doesn't keep the others from it.
func putSkill(targets []string) error {
	var errs []error
	for _, p := range targets {
		old, err := os.ReadFile(p)
		switch {
		case err == nil && bytes.Equal(old, markedSkill(safepitSkill)):
			continue
		case err == nil && !ownSkill(old):
			fmt.Fprintf(cliErr, "kept: %s, which was changed; sp skills install replaces it\n", sanitizeCell(p))
			continue
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			errs = append(errs, err)
			continue
		}
		if err := writeSkill(p); err != nil {
			errs = append(errs, err)
			continue
		}
		fmt.Fprintln(cliErr, "taught coding agents to use sp:", sanitizeCell(p))
	}
	return errors.Join(errs...)
}

func writeSkill(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeLocalFileAtomic(path, markedSkill(safepitSkill), 0o644)
}

func installSkill(targets []string, yes bool) error {
	var write []string
	for _, p := range targets {
		old, err := os.ReadFile(p)
		switch {
		case err == nil && bytes.Equal(old, markedSkill(safepitSkill)):
			fmt.Fprintln(cliErr, "up to date:", sanitizeCell(p))
			continue
		case err == nil && ownSkill(old):
			fmt.Fprintln(cliErr, "replace:", sanitizeCell(p))
		case err == nil:
			fmt.Fprintln(cliErr, "replace, with what was changed in it:", sanitizeCell(p))
		case errors.Is(err, fs.ErrNotExist):
			fmt.Fprintln(cliErr, "create:", sanitizeCell(p))
		default:
			return err
		}
		write = append(write, p)
	}
	if len(write) == 0 {
		return nil
	}
	if !yes {
		if err := askYes("Go on? [y/N] "); err != nil {
			return err
		}
	}
	for _, p := range write {
		if err := writeSkill(p); err != nil {
			return err
		}
	}
	fmt.Fprintln(cliErr, "Installed. Agents that run now see it in their next session.")
	return nil
}
