package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A file that cannot be read is said before a sandbox is made for it.
func TestDevcontainerFilesThatCannotBeRead(t *testing.T) {
	a := useServer(t, nil)
	dir := t.TempDir()
	big, bad, loop := filepath.Join(dir, "big.json"), filepath.Join(dir, "bad.json"), filepath.Join(dir, "loop")
	writeFile(t, big, "{}"+strings.Repeat(" ", maxDevcontainer), 0o600)
	writeFile(t, bad, "{\"image\": \x1b[31m}", 0o600)
	if err := os.Mkdir(loop, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".devcontainer", filepath.Join(loop, ".devcontainer")); err != nil {
		t.Fatal(err)
	}
	for given, want := range map[string]string{
		filepath.Join(dir, "none"): "no such file", big: "is larger than 1 MiB", bad: bad + ": invalid character", loop: "too many",
	} {
		_, out, _, err := sp(t, "", "create", "--devcontainer", given)
		if err == nil || !strings.HasPrefix(err.Error(), "--devcontainer: ") || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "\x1b") || out != "" {
			t.Errorf("%s: %q, %v, want %q", given, out, err, want)
		}
	}
	if a.asked("POST /v1/sandboxes") {
		t.Error("a sandbox was made")
	}
}

// Variables of the project have values; one that has none is refused by name
// in a command.
func TestDevcontainerVariables(t *testing.T) {
	d, err := parseDevcontainer([]byte(`{
		"containerEnv": {"A": "1", "UNKNOWN": "${something:else}"},
		"workspaceFolder": "/w/app",
		"postCreateCommand": ["echo", "${localWorkspaceFolder}", "${containerWorkspaceFolderBasename}", "${containerEnv:A}", "${containerEnv:B:two}"]
	}`), "/home/me/shop")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(d.commands[0].req.Cmd, " "); got != "echo /home/me/shop app 1 two" {
		t.Errorf("runs %q", got)
	}
	if d.env["UNKNOWN"] != "${something:else}" {
		t.Errorf("a variable of another tool: %q", d.env["UNKNOWN"])
	}
	for _, cmd := range []string{`["echo", "${containerEnv:B}"]`, `"echo ${containerEnv:B}"`, `{"x": "echo ${containerEnv:B}"}`} {
		if _, err := parseDevcontainer([]byte(`{"postCreateCommand": `+cmd+`}`), "/p"); err == nil || !strings.Contains(err.Error(), "${containerEnv:B} has no value here") {
			t.Errorf("%s: %v", cmd, err)
		}
	}
	d, err = parseDevcontainer([]byte(`{"onCreateCommand": "  ", "updateContentCommand": [], "postCreateCommand": null}`), "/p")
	if err != nil || len(d.commands) != 0 {
		t.Errorf("commands that are empty: %+v, %v", d, err)
	}
}

// A setup that breaks says at which step, and the sandbox it was for is
// removed.
func TestDevcontainerSetupThatFails(t *testing.T) {
	file := filepath.Join(t.TempDir(), "devcontainer.json")
	writeFile(t, file, `{"image":"debian","workspaceFolder":"/w","remoteUser":"root","forwardPorts":[3000]}`, 0o600)
	const made = `201 {"id":"sb1","state":"running"}`
	for _, tc := range []struct{ exec, preview, want string }{
		{`500 {"error":"no node"}`, ``, "no node"},
		{`200 {"exit_code":1,"stderr":"read-only \u001b[31mdisk\n"}`, ``, "make /w: read-only"},
		{`200 {"exit_code":1}`, ``, "make /w: it failed"},
		{`200 {"exit_code":0}`, `500 {"error":"no gateway"}`, "no gateway"},
	} {
		a := useServer(t, map[string]string{
			"POST /v1/sandboxes": made, "GET /v1/sandboxes/sb1": strings.Replace(made, "201", "200", 1), "DELETE /v1/sandboxes/sb1": "204 ",
			"POST /v1/sandboxes/sb1/exec": tc.exec, "GET /v1/sandboxes/sb1/preview/3000": tc.preview,
		})
		_, out, _, err := sp(t, "", "create", "--devcontainer="+file)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "\x1b") || out != "" {
			t.Errorf("%s: %q, %v, want %q", tc.exec, out, err, tc.want)
		}
		if !a.asked("DELETE /v1/sandboxes/sb1") {
			t.Errorf("%s: the sandbox stays", tc.exec)
		}
	}
}

// The user of the file gets the folder and runs the commands. A port without a
// preview is said, and is no reason to give the sandbox up.
func TestDevcontainerUserAndPorts(t *testing.T) {
	file := filepath.Join(t.TempDir(), "devcontainer.json")
	writeFile(t, file, `{"image":"debian","workspaceFolder":"/w","remoteUser":"node","forwardPorts":[3000,"db:5432",4000],"portsAttributes":{"4000":{"label":"web"}}}`, 0o600)
	a := useServer(t, map[string]string{
		"POST /v1/sandboxes": `201 {"id":"sb1","state":"running"}`, "GET /v1/sandboxes/sb1": `200 {"id":"sb1","state":"running"}`,
		"POST /v1/sandboxes/sb1/exec":        `200 {"exit_code":0}`,
		"GET /v1/sandboxes/sb1/preview/3000": `400 {"error":"no domain \u001b[31mhere"}`,
		"GET /v1/sandboxes/sb1/preview/4000": `200 {"url":"https://4000-sb1.test"}`,
	})
	_, out, errOut, err := sp(t, "", "create", "--devcontainer="+file)
	if err != nil || out != "sb1\n" {
		t.Fatalf("%q, %v: %s", out, err, errOut)
	}
	for _, want := range []string{"Port 3000: no domain", "Port 4000 (web): https://4000-sb1.test\n", "sp: devcontainer: ", "db:5432"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("no %q in:\n%s", want, errOut)
		}
	}
	if strings.Contains(errOut, "\x1b") {
		t.Errorf("an escape in %q", errOut)
	}
	if got := a.body("POST /v1/sandboxes/sb1/exec"); !strings.Contains(got, "chown") || !strings.Contains(got, `"node","w"`) {
		t.Errorf("the folder was not given to the user: the last command is %s", got)
	}
}
