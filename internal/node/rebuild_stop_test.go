package node

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// stopScript must end the user's programs and nothing else: without the agent
// the VM powers off, and the sandbox is lost.
func TestStopScriptSparesTheAgent(t *testing.T) {
	const script, agent = 500, 200
	for name, tc := range map[string]struct {
		parent int // of the agent
		want   string
	}{
		"sandbox":           {1, "TERM 300\nTERM 301\nTERM 303\n"},
		"not in a sandbox?": {300, ""},
	} {
		t.Run(name, func(t *testing.T) {
			proc := t.TempDir()
			for _, p := range []struct {
				pid         int
				comm, state string
				ppid, pgrp  int
			}{
				{1, "guest-agent", "S", 0, 1},
				{2, "kthreadd", "S", 0, 0},
				{9, "kworker/0:0", "I", 2, 0},
				{agent, "exe", "S", tc.parent, 1}, // started as /proc/self/exe
				{300, "sleep", "S", agent, 300},
				{301, "a) S 1 (b", "S", 1, 301},
				{302, "dead", "Z", 1, 302},
				{303, "guest-agent", "S", 300, 300}, // only named so
				{script, "sh", "R", agent, script},
				{501, "cat", "R", script, script},
			} {
				dir := filepath.Join(proc, fmt.Sprint(p.pid))
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				stat := fmt.Sprintf("%d (%s) %s %d %d 1 0 -1\n", p.pid, p.comm, p.state, p.ppid, p.pgrp)
				for file, text := range map[string]string{"stat": stat, "comm": p.comm + "\n"} {
					if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			s, _, ok := strings.Cut(stopScript, "all TERM || exit 0\n")
			for _, r := range [][2]string{{"/proc", proc}, {"stat $$", fmt.Sprint("stat ", script)}, {`kill "-$1" "$p" 2>/dev/null`, `echo "$1 $p"`}} {
				ok = ok && strings.Contains(s, r[0])
				s = strings.ReplaceAll(s, r[0], r[1])
			}
			if !ok {
				t.Fatal("the script changed: this test would send real signals")
			}
			out, _ := exec.Command("/bin/sh", "-c", s+"all TERM").Output()
			if string(out) != tc.want {
				t.Errorf("signals:\n%swant:\n%s", out, tc.want)
			}
		})
	}
}
