package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/oci/ocitest"
	"github.com/Danutu89/safepit/internal/proto"
)

func TestCLISnapshots(t *testing.T) {
	setupTestHome(t)
	a, err := app.Start(t.Context(), app.Config{Role: "all", Runtime: "local", Domain: "safepit-cli.test", Store: "memory",
		EgressAllowPrivate: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	loginCLI(t, a)
	old := importPoll
	importPoll = 5 * time.Millisecond
	t.Cleanup(func() { importPoll = old })

	run := func(cmd func([]string) error, args ...string) string {
		t.Helper()
		out, errOut, err := runCLI(t, "", func() error { return cmd(args) })
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, errOut)
		}
		return strings.TrimSpace(out)
	}
	fails := func(want string, cmd func([]string) error, args ...string) {
		t.Helper()
		if _, _, err := runCLI(t, "", func() error { return cmd(args) }); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v, want %q", args, err, want)
		}
	}
	sh := func(id, script string) string {
		t.Helper()
		_, out, errOut, err := runExecCLI(t, "", []string{id, "--", "sh", "-c", script})
		if err != nil {
			t.Fatalf("%s: %v %s", script, err, errOut)
		}
		return strings.TrimSpace(out)
	}

	id := createCLI(t, "--metadata", "team=x")
	sh(id, "echo one > f")
	if got := run(cmdSnapshot, "save", id, "--name", "base", "--root-only"); !strings.HasPrefix(got, "snap") {
		t.Errorf("save printed %q", got)
	}
	run(cmdSnapshot, "save", "--name", "whole", id)
	fails("--name is required", cmdSnapshot, "save", id)
	fails("already", cmdSnapshot, "save", id, "--name", "base")
	if got := run(cmdSnapshot, "ls", "-q"); got != "base\nwhole" {
		t.Errorf("ls -q: %q", got)
	}
	table := strings.Split(run(cmdSnapshot, "ls"), "\n")
	if len(table) != 3 || !strings.Contains(table[1], "ready  files ") || !strings.Contains(table[2], "files+memory") || !strings.Contains(table[1], id) {
		t.Errorf("ls:\n%s", strings.Join(table, "\n"))
	}
	if got := run(cmdSnapshot, "files", "base"); !strings.HasSuffix(got, " f") {
		t.Errorf("files: %q", got)
	}
	fails("no such directory", cmdSnapshot, "files", "base", "/nothing")

	sh(id, "echo two > f")
	fails("nothing was changed", cmdRestore, id, "--snapshot", "base")
	if got := sh(id, "cat f"); got != "two" {
		t.Errorf("restored without a yes: %q", got)
	}
	if got := run(cmdRestore, id, "--snapshot", "base", "--yes"); got != id {
		t.Errorf("restore printed %q", got)
	}
	if got := sh(id, "cat f"); got != "one" {
		t.Errorf("after the restore: %q", got)
	}

	made := createCLI(t, "--snapshot", "base")
	if got := sh(made, "cat f"); got != "one" {
		t.Errorf("a new one has %q", got)
	}
	fails("snapshot not found", cmdCreate, "--snapshot", "gone")
	fails("can't be used with", cmdCreate, "--snapshot", "base", "--template", "base")

	forks := strings.Fields(run(cmdFork, id, "--count", "3"))
	if len(forks) != 3 || sh(forks[2], "cat f") != "one" {
		t.Errorf("forks: %v", forks)
	}
	forks = append(forks, run(cmdFork, id))
	got := strings.Fields(run(cmdLs, "-q", "--meta", "fork_of="+id, "--meta", "team=x"))
	slices.Sort(got)
	if slices.Sort(forks); !slices.Equal(got, forks) {
		t.Errorf("ls --meta: %v, want %v", got, forks)
	}
	fails("from 1 to 10", cmdFork, id, "--count", "11")
	fails("from 1 to 10", cmdFork, id, "--count", "0")

	ref := ocitest.Image(t, []string{"GREETING=hi"}, map[string]string{"f": "of the image"})
	run(cmdSnapshot, "import", ref, "--name", "img")
	if got := sh(createCLI(t, "--snapshot", "img"), `echo "$GREETING $(cat f)"`); got != "hi of the image" {
		t.Errorf("a sandbox of the image: %q", got)
	}
	var sized proto.Snapshot
	if err := json.Unmarshal([]byte(run(cmdSnapshot, "import", ref, "--name", "sized", "--vcpus", "2", "--memory", "1G", "--disk", "6G", "--json")), &sized); err != nil || sized.VCPUs != 2 || sized.MemoryMiB != 1024 || sized.DiskMiB != 6144 {
		t.Errorf("%+v, %v", sized, err)
	}
	fails("the import failed: ", cmdSnapshot, "import", ref+"0", "--name", "none")
	if got := run(cmdSnapshot, "rm", "base", "none"); got != "base\nnone" {
		t.Errorf("rm printed %q", got)
	}
	fails("snapshot not found", cmdSnapshot, "rm", "base")
	fails("unknown snapshot command", cmdSnapshot, "prune-images")
}

// What an older server ignores must not look done.
func TestNewFlagsOnAnOlderServer(t *testing.T) {
	setupTestHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/fork"):
			_ = json.NewEncoder(w).Encode(proto.Sandbox{ID: "sbfork"})
		case r.URL.Path == "/v1/sandboxes" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode([]proto.Sandbox{{ID: "sbother"}, {ID: "sbmine", Metadata: map[string]string{"k": "v"}}})
		case r.URL.Path == "/v1/sandboxes":
			t.Error("created a sandbox without its snapshot")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	if out, _, err := runCLI(t, "", func() error { return cmdLs([]string{"-q", "--meta", "k=v"}) }); err != nil || out != "sbmine\n" {
		t.Errorf("ls --meta: %q %v", out, err)
	}
	if _, _, err := runCLI(t, "", func() error { return cmdFork([]string{"sb1", "--count", "2"}) }); err == nil || !strings.Contains(err.Error(), "made 1 forks and not 2") || !strings.Contains(err.Error(), "sbfork") {
		t.Errorf("fork --count: %v", err)
	}
	if out, _, err := runCLI(t, "", func() error { return cmdFork([]string{"sb1"}) }); err != nil || out != "sbfork\n" {
		t.Errorf("fork: %q %v", out, err)
	}
	if _, _, err := runCLI(t, "", func() error { return cmdCreate([]string{"--snapshot", "base"}) }); err == nil {
		t.Error("create --snapshot worked")
	}
}

func TestSnapshotsPruneTemplatesArguments(t *testing.T) {
	for want, args := range map[string][]string{
		"usage: sp snapshots prune-images|prune-templates": nil,
		"want prune-images or prune-templates":             {"prune"},
		"want the s3:// URL of the store":                  {"prune-templates", "--snapshots", "disk:/x"},
		"is too short":                                     {"prune-templates", "--snapshots", "s3://b?endpoint=http://127.0.0.1:1", "--older-than", "1h"},
	} {
		if err := cmdSnapshots(args); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v, want %q", args, err, want)
		}
	}
}
