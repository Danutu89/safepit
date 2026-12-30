//go:build linux

package runtime

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"testing"

	"github.com/Danutu89/safepit/internal/templates"
)

// TestRealGVisorTemplateReplaced installs a template over the one that a sandbox
// runs on, as `sp template pull --replace` does: the sandbox keeps its files, a
// new one gets the new files, and the old ones go once nobody runs on them.
// A sandbox that hibernated is another matter: runsc maps the programs from the
// template, so it does not wake over another build of the guest-agent.
func TestRealGVisorTemplateReplaced(t *testing.T) {
	g := realGVisor(t)
	from := filepath.Join(g.TemplatesDir, "base", "rootfs")
	data := t.TempDir()
	g.DataDir, g.TemplatesDir = filepath.Join(data, "containers"), filepath.Join(data, "templates")
	d, err := templates.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	install := func(version string) (inUse bool) {
		t.Helper()
		etc := t.TempDir()
		for _, f := range []string{"version", "other"} {
			if err := os.WriteFile(filepath.Join(etc, f), []byte(version+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		a, err := d.NewArchive()
		if err != nil {
			t.Fatal(err)
		}
		var msg bytes.Buffer
		tar := exec.Command("tar", "--numeric-owner", "--transform=s,^version$,etc/version,", "--transform=s,^other$,etc/other,",
			"-cf", "-", "-C", from, ".", "-C", etc, "version", "other")
		tar.Stdout, tar.Stderr = a, &msg
		if err := tar.Run(); err != nil {
			t.Fatalf("tar: %v: %s", err, msg.String())
		}
		inUse, err = d.Install(t.Context(), a, templates.Template{Name: "base", Runtime: templates.GVisor, Arch: goruntime.GOARCH, Sum: a.Sum()})
		if err != nil {
			t.Fatal(err)
		}
		return inUse
	}
	if install("one") {
		t.Error("the first one replaced something")
	}
	if _, err := g.Create(t.Context(), Spec{ID: "gvtplold", MemoryMiB: 256, DiskMiB: 100}); err != nil {
		t.Fatal(err)
	}
	old := realGuest(t, g, "gvtplold")
	if r := realShell(t, old, "cat /etc/version"); r.Stdout != "one\n" {
		t.Fatalf("before: %+v", r)
	}
	if !install("two") {
		t.Error("the files of a sandbox that runs were not kept")
	}
	// One file that it has read, one that it has not, and a program.
	if r := realShell(t, old, "cat /etc/version /etc/other; bash -c 'echo runs'"); r.Stdout != "one\none\nruns\n" {
		t.Errorf("the sandbox that ran: %+v", r)
	}
	if _, err := g.Create(t.Context(), Spec{ID: "gvtplnew", MemoryMiB: 256, DiskMiB: 100}); err != nil {
		t.Fatal(err)
	}
	if r := realShell(t, realGuest(t, g, "gvtplnew"), "cat /etc/version /etc/other"); r.Stdout != "two\ntwo\n" {
		t.Errorf("a new sandbox: %+v", r)
	}
	if err := g.Destroy(t.Context(), "gvtplold"); err != nil {
		t.Fatal(err)
	}
	if inUse, err := d.Prune("base"); err != nil || inUse {
		t.Errorf("the old files are still there: %v %v", inUse, err)
	}
	if old, _ := filepath.Glob(filepath.Join(g.TemplatesDir, "base", ".old-*")); len(old) != 0 {
		t.Errorf("left: %v", old)
	}
}
