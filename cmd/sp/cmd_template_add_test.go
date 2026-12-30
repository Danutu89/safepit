package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/templates"
)

func runTemplate(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runCLI(t, "", func() error { return cmdTemplate(args) })
}

// A template goes in and out of a server that runs, which starts sandboxes from
// it in between. The files are for Firecracker; the sandboxes are local ones.
func TestTemplateAddAndRemove(t *testing.T) {
	data := templateServer(t, templates.Firecracker)
	a, err := app.Start(context.Background(), app.Config{Role: "all", Runtime: "local", Domain: "safepit-cli.test", DataDir: data, Store: "sqlite",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	c, err := client.New(client.Config{BaseURL: a.URL, APIKey: a.APIKey, HTTPClient: &http.Client{Transport: &http.Transport{}}})
	if err != nil {
		t.Fatal(err)
	}
	const name = "php-8.3"
	body := templateTar(t, "0.2.0", "php", 183)
	file := filepath.Join(t.TempDir(), "php.tar.gz")
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	add := []string{"add", name, "--from", file, "--sha256", hexSum(body), "--vcpus", "2", "--memory", "1G", "--disk", "8G", "--description", "PHP 8.3"}

	// What is refused leaves neither files nor a template.
	for want, args := range map[string][]string{
		"checksum mismatch":         {"add", name, "--from", file, "--sha256", hexSum("x")},
		"go together":               {"add", name, "--from", file},
		"template of Safepit":       {"add", "base", "--from", file, "--sha256", hexSum(body)},
		"must be 1 to 63":           {"add", "../x", "--from", file, "--sha256", hexSum(body)},
		"vcpus must be":             {"add", name, "--from", file, "--sha256", hexSum(body), "--vcpus", "1000"},
		"there is no template":      {"rm", name},
		"is not a name":             {"rm", "../vms"},
		"there is no safepit.db in": {"add", name, "--data-dir", t.TempDir()},
	} {
		_, _, err := runTemplate(t, args...)
		wantErr(t, err, want)
	}
	if _, err := os.Stat(filepath.Join(data, "templates", name)); !os.IsNotExist(err) {
		t.Fatalf("files of a template that was refused: %v", err)
	}

	out, msg, err := runTemplate(t, add...)
	wantOut(t, out, err, "added template "+name)
	if got := installedVersion(data, templates.Firecracker, name); got != "php" || strings.Count(msg, "No restart is needed") != 1 {
		t.Fatalf("installed %q: %s", got, msg)
	}
	// Other files are not a matter of the size.
	other := templateTar(t, "0.2.0", "other", 183)
	otherFile := filepath.Join(t.TempDir(), "other.tar.gz")
	if err := os.WriteFile(otherFile, []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	swap := append([]string{}, add...)
	swap[3], swap[5] = otherFile, hexSum(other)
	_, _, err = runTemplate(t, swap...)
	wantErr(t, err, "add --replace")
	if got := installedVersion(data, templates.Firecracker, name); got != "php" {
		t.Fatalf("add replaced the files with %q", got)
	}
	if _, _, err = runTemplate(t, append(swap, "--replace")...); err != nil || installedVersion(data, templates.Firecracker, name) != "other" {
		t.Fatalf("with --replace: %v", err)
	}
	if _, _, err = runTemplate(t, append(add, "--replace")...); err != nil {
		t.Fatal(err)
	}
	// Again, as after a lost connection: nothing changes. Another size is refused.
	out, _, err = runTemplate(t, add...)
	wantOut(t, out, err, "has the template "+name+" already")
	_, _, err = runTemplate(t, "add", name, "--vcpus", "1")
	wantErr(t, err, "already; remove it first")

	sb, err := c.CreateSandbox(t.Context(), proto.CreateSandboxRequest{Template: name})
	if err != nil {
		t.Fatal(err)
	}
	if want := (proto.Size{VCPUs: 2, MemoryMiB: 1024, DiskMiB: 8192}); sb.Template != name || sb.Size == nil || *sb.Size != want {
		t.Errorf("%s with %+v", sb.Template, sb.Size)
	}
	_, _, err = runTemplate(t, "rm", name)
	wantErr(t, err, "in use by 1 sandbox; nothing was changed")
	if installedVersion(data, templates.Firecracker, name) != "php" {
		t.Fatal("the files are gone")
	}
	if err := c.DeleteSandbox(t.Context(), sb.ID); err != nil {
		t.Fatal(err)
	}
	out, _, err = runTemplate(t, "rm", name)
	wantOut(t, out, err, "removed template "+name)
	if _, err := os.Stat(filepath.Join(data, "templates", name)); !os.IsNotExist(err) || len(leftovers(t, data)) != 0 {
		t.Errorf("left: %v, %v", err, leftovers(t, data))
	}
	if _, err := c.CreateSandbox(t.Context(), proto.CreateSandboxRequest{Template: name}); err == nil || !strings.Contains(err.Error(), "unknown template") {
		t.Errorf("a create after it: %v", err)
	}
	_, _, err = runTemplate(t, "rm", "docker")
	wantErr(t, err, "template of Safepit")
}

// Files without a row go only when asked for by a flag; one with a row and no
// files needs no root.
func TestTemplateRemoveHalves(t *testing.T) {
	data := templateServer(t, templates.GVisor)
	st, err := store.OpenSQLite(filepath.Join(data, "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	body := templateTar(t, "0.2.0", "bun", 183)
	file := filepath.Join(t.TempDir(), "bun.tar")
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = runPull(t, "bun", "--from", file, "--sha256", hexSum(body))
	if err != nil {
		t.Fatal(err)
	}
	// The store may not be that of the gateway, which may need the files.
	_, _, err = runTemplate(t, "rm", "bun")
	wantErr(t, err, filepath.Join(data, "safepit.db"))
	wantErr(t, err, "--files-only")
	if installedVersion(data, templates.GVisor, "bun") != "bun" {
		t.Fatal("the files are gone")
	}
	pullIsRoot = func() bool { return false }
	_, _, err = runTemplate(t, "rm", "bun", "--files-only")
	wantErr(t, err, "as root")
	pullIsRoot = func() bool { return true }
	_, _, err = runTemplate(t, "rm", "bun", "--files-only", "--store", "sqlite")
	wantErr(t, err, "--store")
	_, _, err = runTemplate(t, "rm", "base", "--files-only")
	wantErr(t, err, "template of Safepit")
	// As on a node that joined, which has no store.
	if err := os.Rename(filepath.Join(data, "safepit.db"), filepath.Join(data, "elsewhere.db")); err != nil {
		t.Fatal(err)
	}
	out, _, err := runTemplate(t, "rm", "bun", "--files-only")
	wantOut(t, out, err, "removed the files of template bun")
	_, _, err = runTemplate(t, "rm", "bun", "--files-only")
	wantErr(t, err, "no files")
	if err := os.Rename(filepath.Join(data, "elsewhere.db"), filepath.Join(data, "safepit.db")); err != nil {
		t.Fatal(err)
	}

	pullIsRoot = func() bool { return false }
	out, msg, err := runTemplate(t, "add", "bun")
	wantOut(t, out, err, "added template bun")
	if !strings.Contains(msg, "not installed yet") {
		t.Errorf("stderr: %q", msg)
	}
	out, _, err = runTemplate(t, "rm", "bun")
	wantOut(t, out, err, "removed template bun")
}

func TestStoreNameHasNoPassword(t *testing.T) {
	for dsn, want := range map[string]string{"": "/d/safepit.db", "sqlite": "/d/safepit.db", "sqlite:/x.db": "/x.db", "file": "/d/state.json",
		"postgres://u:hush@h/db": "Postgres", "host=h password=hush": "--store"} {
		if got := storeName("/d", dsn); !strings.Contains(got, want) || strings.Contains(got, "hush") {
			t.Errorf("%q: %q", dsn, got)
		}
	}
}
