package main

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// safepitSkill teaches a coding agent to use sp.
//
//go:embed skill/SKILL.md
var safepitSkill []byte

const skillsUsage = "usage: sp skills install [-y] [--dir PATH]"

// skillHomes are the folders of coding agents in a home directory, and where in
// them skills go.
var skillHomes = []struct{ agent, skills string }{
	{".claude", "skills"},
	{".agents", "skills"},
	{".gemini", "config/skills"},
}

func cmdSkills(args []string) error {
	if len(args) == 0 {
		return errors.New(skillsUsage)
	}
	switch args[0] {
	case "install":
		return skillsInstall(args[1:])
	case "-h", "-help", "--help", "help":
		fmt.Fprintln(cliErr, skillsUsage)
		return nil
	}
	return fmt.Errorf("skills: unknown command %q\n%s", args[0], skillsUsage)
}

func skillsInstall(args []string) error {
	fs := cliFlagSet("skills install")
	yes := fs.Bool("y", false, "do not ask first")
	dir := fs.String("dir", "", "install into this skills folder only, as `PATH`/safepit/SKILL.md")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, skillsUsage)
		fmt.Fprintln(cliErr, "Writes a skill that teaches coding agents to use sp, for those that have a folder in")
		fmt.Fprintln(cliErr, "your home: ~/.claude, ~/.agents and ~/.gemini. Run it again after sp upgrade.")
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
		targets = []string{filepath.Join(*dir, "safepit", "SKILL.md")}
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		for _, h := range skillHomes {
			if st, err := os.Stat(filepath.Join(home, h.agent)); err == nil && st.IsDir() {
				targets = append(targets, filepath.Join(home, h.agent, h.skills, "safepit", "SKILL.md"))
			}
		}
		if len(targets) == 0 {
			return errors.New("no coding agent has a folder in your home (~/.claude, ~/.agents, ~/.gemini): give its skills folder with --dir")
		}
	}
	return installSkill(targets, *yes)
}

func installSkill(targets []string, yes bool) error {
	var write []string
	for _, p := range targets {
		old, err := os.ReadFile(p)
		switch {
		case err == nil && bytes.Equal(old, safepitSkill):
			fmt.Fprintln(cliErr, "up to date:", sanitizeCell(p))
			continue
		case err == nil:
			fmt.Fprintln(cliErr, "replace:", sanitizeCell(p))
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
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := writeLocalFileAtomic(p, safepitSkill, 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintln(cliErr, "Installed. Agents that run now see it in their next session.")
	return nil
}
