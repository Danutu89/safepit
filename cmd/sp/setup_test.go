package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func scriptFile(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "setup.sh")
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// sandboxesCLI is what `sp ls` knows.
func sandboxesCLI(t *testing.T) []proto.Sandbox {
	t.Helper()
	out, _, err := runCLI(t, "", func() error { return cmdLs([]string{"--json"}) })
	var list []proto.Sandbox
	if err != nil || json.Unmarshal([]byte(out), &list) != nil {
		t.Fatalf("ls: %q %v", out, err)
	}
	return list
}

func TestCreateWithASetupFile(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	for name, script := range map[string]string{
		"sh":        "echo to-stdout\necho to-stderr >&2\nprintf \"$MARK\" > made\n",
		"with a #!": "#!/usr/bin/env bash\necho to-stdout; echo to-stderr >&2\n[[ -n $BASH_VERSION ]] && printf \"$MARK\" > made\n",
	} {
		t.Run(name, func(t *testing.T) {
			out, errOut, err := runCLI(t, "", func() error { return cmdCreate([]string{"-e", "MARK=here", "--setup-file", scriptFile(t, script)}) })
			if err != nil {
				t.Fatalf("%v\n%s", err, errOut)
			}
			id := strings.TrimSpace(out)
			if out != id+"\n" || !strings.HasPrefix(id, "sb") {
				t.Fatalf("stdout is for the id: %q", out)
			}
			if !strings.Contains(errOut, "running the setup file...\n") || !strings.Contains(errOut, "to-stdout\n") || !strings.Contains(errOut, "to-stderr\n") {
				t.Errorf("stderr: %q", errOut)
			}
			code, out, _, err := runExecCLI(t, "", []string{"--shell", "cat made; ls -A | grep -c setup", id})
			if err != nil || out != "here0\n" {
				t.Errorf("after the setup: %d %q %v", code, out, err)
			}
		})
	}
}

func TestASetupThatFailsLeavesNoSandbox(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	out, errOut, err := runCLI(t, "", func() error {
		return cmdCreate([]string{"--setup-file", scriptFile(t, "echo about to fail; echo 'no such package' >&2; exit 42")})
	})
	if err == nil || !strings.Contains(err.Error(), "the setup file failed with exit code 42") || !strings.Contains(err.Error(), "was deleted") {
		t.Fatalf("got %v", err)
	}
	if out != "" || !strings.Contains(errOut, "no such package\n") {
		t.Fatalf("stdout %q, stderr %q", out, errOut)
	}
	if list := sandboxesCLI(t); len(list) != 0 {
		t.Fatalf("left: %+v", list)
	}
}

func TestSetupFilesThatAreRefused(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	for want, path := range map[string]string{
		"larger than 64 KiB": scriptFile(t, "#"+strings.Repeat("x", 64<<10)),
		"is empty":           scriptFile(t, " \n"),
		"is a directory":     t.TempDir(),
		"no such file":       filepath.Join(t.TempDir(), "none"),
	} {
		if _, _, err := runCLI(t, "", func() error { return cmdCreate([]string{"--setup-file", path}) }); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	if list := sandboxesCLI(t); len(list) != 0 {
		t.Fatalf("a sandbox was created: %+v", list)
	}
	if b, err := readSetupFile(scriptFile(t, "#"+strings.Repeat("x", 64<<10-1))); err != nil || len(b) != 64<<10 {
		t.Errorf("exactly 64 KiB: %d, %v", len(b), err)
	}
}
