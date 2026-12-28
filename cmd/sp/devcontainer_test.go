package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestParseDevcontainer(t *testing.T) {
	t.Setenv("DEV_SECRET", "of-this-computer")
	d, err := parseDevcontainer([]byte(`{
	// a comment, with "quotes" and a , at the end,
	"name": "x // not a comment",
	"image": "mcr.microsoft.com/devcontainers/typescript-node:22", /* more
	of it */
	"containerEnv": {"A": "1", "URL": "http://x/*y*/,}", "GONE": "x"},
	"remoteEnv": {"B": "${containerEnv:A}2", "GONE": null, "TOKEN": "${localEnv:DEV_SECRET}", "MODE": "${localEnv:MODE:dev}", "DIR": "${containerWorkspaceFolder}/bin"},
	"workspaceFolder": "/workspaces/${localWorkspaceFolderBasename}",
	"onCreateCommand": ["touch", "a b"],
	"postCreateCommand": {"web": "npm ci && echo ${containerEnv:A}", "api": ["make", "api"]},
	"postStartCommand": "npm start",
	"forwardPorts": [3000, "db:5432", "localhost:8080"],
	"portsAttributes": {"3000": {"label": "web"}},
	"hostRequirements": {"cpus": 4, "memory": "8gb", "storage": "32gb"},
	"remoteUser": "node",
	"features": {"ghcr.io/devcontainers/features/go:1": {},},
}`), "/home/me/shop")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"A": "1", "URL": "http://x/*y*/,}", "B": "12", "MODE": "dev", "DIR": "/workspaces/shop/bin"}; !maps.Equal(d.env, want) {
		t.Errorf("env %v, want %v", d.env, want)
	}
	if d.folder != "/workspaces/shop" || d.template != agentTemplate || d.user != "node" {
		t.Errorf("folder %s, template %s, user %s", d.folder, d.template, d.user)
	}
	if want := (proto.Size{VCPUs: 4, MemoryMiB: 8192, DiskMiB: 32768}); d.size != want {
		t.Errorf("size %+v", d.size)
	}
	if want := []devCommand{
		{"onCreateCommand", proto.ExecRequest{Cmd: []string{"touch", "a b"}}},
		{"postCreateCommand.api", proto.ExecRequest{Cmd: []string{"make", "api"}}},
		{"postCreateCommand.web", proto.ExecRequest{Shell: "npm ci && echo 1"}},
	}; !reflect.DeepEqual(d.commands, want) {
		t.Errorf("commands %+v", d.commands)
	}
	if want := []devPort{{3000, "web"}, {8080, ""}}; !slices.Equal(d.ports, want) {
		t.Errorf("ports %v", d.ports)
	}
	notes := strings.Join(d.notes, "\n")
	for _, want := range []string{"postStartCommand is not used", "features are not installed: ghcr.io/devcontainers/features/go:1", "db:5432", "remoteEnv TOKEN is not set: it needs ${localEnv:DEV_SECRET}"} {
		if !strings.Contains(notes, want) {
			t.Errorf("no note with %q in:\n%s", want, notes)
		}
	}
	if strings.Contains(notes, "of-this-computer") {
		t.Error("a value of this computer's environment was read")
	}
	if got := d.vars(map[string]string{"A": "mine", "C": "3"}); got["A"] != "mine" || got["B"] != "12" || got["C"] != "3" {
		t.Errorf("-e must win: %v", got)
	}
	req := proto.CreateSandboxRequest{VCPUs: 1}
	if d.resize(&req); req.VCPUs != 1 || req.MemoryMiB != 8192 || req.DiskMiB != 32768 {
		t.Errorf("--vcpus must win: %+v", req)
	}
}

func TestDevcontainerTemplates(t *testing.T) {
	for file, want := range map[string]string{
		`{}`: agentTemplate,
		`{"image":"mcr.microsoft.com/devcontainers/base:ubuntu"}`:                                "base",
		`{"image":"debian:13-slim"}`:                                                             "base",
		`{"image":"debian","features":{"ghcr.io/devcontainers/features/node:1":{}}}`:             agentTemplate,
		`{"image":"debian","features":{"ghcr.io/devcontainers/features/docker-in-docker:2":{}}}`: "docker",
		`{"image":"node:22"}`:                                                  agentTemplate,
		`{"image":"mcr.microsoft.com/devcontainers/go:1"}`:                     agentTemplate,
		`{"image":"example.com/ours@sha256:00"}`:                               agentTemplate,
		`{"build":{"dockerfile":"Dockerfile"}}`:                                agentTemplate,
		`{"image":"node:22","customizations":{"safepit":{"template":"navi"}}}`: "navi",
	} {
		d, err := parseDevcontainer([]byte(file), "/p")
		if err != nil || d.template != want {
			t.Errorf("%s: %+v, %v, want %s", file, d, err, want)
		}
	}
}

func TestDevcontainersThatAreRefused(t *testing.T) {
	for file, want := range map[string]string{
		``:                                      "unexpected end",
		`[]`:                                    "cannot unmarshal",
		`{"a": 1 /* open`:                       "invalid character",
		`{"containerEnv":{"A B":"1"}}`:          "is not a variable",
		`{"containerEnv":{"A":"x\u0000y"}}`:     "is not a variable",
		`{"workspaceFolder":"here"}`:            "want an absolute path",
		`{"workspaceFolder":"/${localEnv:X}"}`:  "want an absolute path",
		`{"postCreateCommand":5}`:               "want a string",
		`{"postCreateCommand":[1]}`:             "want a string",
		`{"postCreateCommand":{"a":{"b":"c"}}}`: "postCreateCommand.a: want a string",
		`{"postCreateCommand":"echo ${localEnv:TOKEN}"}`: "${localEnv:TOKEN} has no value here",
		`{"forwardPorts":[70000]}`:                       "is not a port",
		`{"forwardPorts":["web"]}`:                       "is not a port",
		`{"hostRequirements":{"cpus":99}}`:               "hostRequirements.cpus",
		`{"hostRequirements":{"memory":"lots"}}`:         "hostRequirements.memory",
	} {
		if _, err := parseDevcontainer([]byte(file), "/p"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", file, err, want)
		}
	}
}

func TestPlainJSON(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":"//x", /*c*/ "b":[1,2,],}`: `{"a":"//x","b":[1,2]}`,
		"{\"a\":1, // x,\n}":             `{"a":1}`,
		`{"a":"\"/*",}`:                  `{"a":"\"/*"}`,
		"\ufeff{\"a\":\",}\"}":           `{"a":",}"}`,
		`{"a":[/**/]}`:                   `{"a":[]}`,
	} {
		var got any
		if err := json.Unmarshal(plainJSON([]byte(in)), &got); err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if b, _ := json.Marshal(got); string(b) != want {
			t.Errorf("%s: %s, want %s", in, b, want)
		}
	}
	for _, in := range []string{``, `"`, `"\`, `/`, `/*`, `{"a":1,,}`, `[,]`} { // no panic, and still wrong
		if json.Valid(plainJSON([]byte(in))) && in != `[,]` {
			t.Errorf("%q became valid", in)
		}
	}
}

func TestFindDevcontainer(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := findDevcontainer(dir); err == nil || !strings.Contains(err.Error(), "has no .devcontainer") {
		t.Fatalf("nothing there: %v", err)
	}
	for _, name := range []string{"devcontainer.json", ".devcontainer.json", ".devcontainer/devcontainer.json"} { // the last one wins
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, given := range []string{dir, p} {
			if file, project, err := findDevcontainer(given); err != nil || file != p || project != dir {
				t.Errorf("%s: %s, %s, %v", given, file, project, err)
			}
		}
	}
	other := filepath.Join(dir, ".devcontainer", "go", "devcontainer.json")
	if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, project, err := findDevcontainer(other); err != nil || project != dir {
		t.Errorf("one of many: %s, %v", project, err)
	}
}

func TestDevcontainerFlagWithAndWithoutAValue(t *testing.T) {
	for in, want := range map[string]string{
		"--devcontainer":               "--devcontainer",
		"--devcontainer --json":        "--devcontainer --json",
		"--devcontainer app":           "--devcontainer=app",
		"-devcontainer app --json":     "-devcontainer=app --json",
		"--devcontainer=app":           "--devcontainer=app",
		"--json -- --devcontainer app": "--json -- --devcontainer app",
	} {
		if got := strings.Join(joinValue(strings.Fields(in), "devcontainer"), " "); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

func TestCreateFromADevcontainer(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	project := filepath.Join(t.TempDir(), "shop")
	if err := os.MkdirAll(filepath.Join(project, ".devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"package.json": "{}",
		".devcontainer/devcontainer.json": `{
			"image": "debian:13", // no tools
			"containerEnv": {"GREETING": "hello"},
			"remoteEnv": {"WHO": "you"},
			"workspaceFolder": "/work/shop",
			"remoteUser": "root",
			"postCreateCommand": "ls package.json && echo \"$GREETING $WHO\" > made",
			"forwardPorts": [3000],
		}`,
	} {
		if err := os.WriteFile(filepath.Join(project, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, errOut, err := runCLI(t, "", func() error { return cmdCreate([]string{"--upload", "-e", "WHO=me", "--devcontainer", project}) })
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	id := strings.TrimSpace(out)
	for _, want := range []string{"the image debian:13 is not used: the sandbox starts from the template base", "running postCreateCommand...\n", "Port 3000: http"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("no %q in:\n%s", want, errOut)
		}
	}
	code, out, errOut, err := runExecCLI(t, "", []string{"--shell", "cat work/shop/made", id})
	if err != nil || code != 0 || out != "hello me\n" {
		t.Fatalf("what the command made: %d %q %q %v", code, out, errOut, err)
	}

	// Without its files the command fails, and that is said before.
	_, errOut, err = runCLI(t, "", func() error { return cmdCreate([]string{"--devcontainer=" + project}) })
	if err == nil || !strings.Contains(err.Error(), "postCreateCommand failed with exit code") || !strings.Contains(errOut, "--upload copies "+project) {
		t.Fatalf("%v\n%s", err, errOut)
	}
	if list := sandboxesCLI(t); len(list) != 1 || list[0].ID != id {
		t.Fatalf("sandboxes: %+v", list)
	}
}
