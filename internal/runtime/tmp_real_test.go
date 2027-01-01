//go:build linux

package runtime

import (
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// tmpPlace says what /tmp is on: the type of the mount on /tmp itself, if there
// is one, then those of the file systems of /tmp and /, its mode and what is in it
// but the state of the guest-agent, which it makes there when it starts.
const tmpPlace = `awk '$5 == "/tmp" { for (i = 7; $i != "-"; i++); print $(i + 1) }' /proc/self/mountinfo | tr '\n' ' '; echo
stat -f -c %T /tmp; stat -f -c %T /; stat -c %a /tmp; LC_ALL=C ls -A /tmp | grep -v '^sp-guest-state' | tr '\n' ' '; echo`

// tmpReport is what one reads to know where /tmp is.
const tmpReport = `findmnt /tmp; echo "findmnt /tmp: exit $?"; findmnt -T /tmp; stat -f /tmp`

// checkTmpOnDisk fails when /tmp of the sandbox is not on the disk of its root,
// or is not the empty /tmp of everyone that the init leaves, with only left in it.
func checkTmpOnDisk(t *testing.T, c *guest.Client, what, left string) {
	t.Helper()
	r := realShell(t, c, tmpPlace)
	lines := strings.Split(r.Stdout, "\n")
	if r.ExitCode != 0 || len(lines) < 5 {
		t.Fatalf("%s: %+v", what, r)
	}
	if mounted, tmp, root, mode, ls := strings.TrimSpace(lines[0]), lines[1], lines[2], lines[3], strings.TrimSpace(lines[4]); mounted != "" || tmp != root {
		t.Errorf("%s: /tmp is on %s (mounted: %q), / on %s", what, tmp, mounted, root)
	} else if mode != "1777" || ls != left {
		t.Errorf("%s: /tmp has the mode %s and %q in it, want 1777 and %q", what, mode, ls, left)
	}
	t.Logf("%s:\n%s", what, realShell(t, c, tmpReport).Stdout)
}

// tmpBig writes to /tmp twice the memory of a microVM of 256 MiB: only a disk
// has room for it. Not on gVisor: there what is written to the disk is in the
// sandbox's memory until the host has written it out, and about as much as the
// memory at once may end the sandbox, in /tmp as in /root.
const tmpBig = `head -c 512m /dev/zero > /tmp/big && stat -c %s /tmp/big; rm -f /tmp/big`

// TestRealGVisorTmpOnDisk: in a sandbox of each template that is installed, /tmp
// is on the disk: runsc would have put it in memory. So it stays there after a
// snapshot, and in a sandbox that starts from the files of one.
func TestRealGVisorTmpOnDisk(t *testing.T) {
	g := realGVisor(t)
	names, err := g.Templates()
	if err != nil || len(names) == 0 {
		t.Fatalf("templates in %s: %v %v", g.TemplatesDir, names, err)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			spec := Spec{ID: "gvtmp", Template: name, MemoryMiB: 256, DiskMiB: 2048}
			if _, err := g.Create(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			defer g.Destroy(t.Context(), spec.ID)
			c := realGuest(t, g, spec.ID)
			checkTmpOnDisk(t, c, "new", guest.TmpKeep)
			if name != "base" {
				return
			}
			store, err := snapshot.NewDisk(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			realShell(t, c, "echo kept > /tmp/f; sync")
			m, err := g.Snapshot(t.Context(), spec.ID, store, "s/")
			if err != nil {
				t.Fatal(err)
			}
			restored := Spec{ID: "gvtmp2", Template: name, MemoryMiB: 256, DiskMiB: 2048}
			if _, err := g.Restore(t.Context(), restored, store, m); err != nil {
				t.Fatal(err)
			}
			checkTmpOnDisk(t, realGuest(t, g, restored.ID), "restored", guest.TmpKeep+" f")
			if err := g.Destroy(t.Context(), restored.ID); err != nil {
				t.Fatal(err)
			}
			// It boots from the files: /tmp is emptied, and is still not a tmpfs.
			m, err = g.Save(t.Context(), spec.ID, store, "r/", SaveOptions{RootOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := g.Restore(t.Context(), restored, store, m); err != nil {
				t.Fatal(err)
			}
			defer g.Destroy(t.Context(), restored.ID)
			checkTmpOnDisk(t, realGuest(t, g, restored.ID), "from the files", guest.TmpKeep)
		})
	}
}

// TestRealFirecrackerTmpOnDisk: the same in a microVM, where the init leaves /tmp
// on the disk and empty.
func TestRealFirecrackerTmpOnDisk(t *testing.T) {
	f := realFirecracker(t, Options{})
	names, err := f.Templates()
	if err != nil || len(names) == 0 {
		t.Fatalf("templates in %s: %v %v", f.TemplatesDir, names, err)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			spec := Spec{ID: "fctmp", Template: name, MemoryMiB: 256}
			step(t, "create", func() error { _, err := f.Create(t.Context(), spec); return err })
			defer f.Destroy(t.Context(), spec.ID)
			c := realFCGuest(t, f, spec.ID)
			checkTmpOnDisk(t, c, "new", "")
			if r := realShell(t, c, tmpBig); r.Stdout != "536870912\n" {
				t.Fatalf("twice its memory in /tmp: %+v", r)
			}
			if name != "base" {
				return
			}
			store, err := snapshot.NewDisk(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			realShell(t, c, "echo kept > /tmp/f; sync")
			var m *snapshot.Manifest
			step(t, "snapshot", func() (err error) { m, err = f.Snapshot(t.Context(), spec.ID, store, "s/"); return err })
			restored := Spec{ID: "fctmp2", Template: name, MemoryMiB: 256}
			step(t, "restore", func() error { _, err := f.Restore(t.Context(), restored, store, m); return err })
			checkTmpOnDisk(t, realFCGuest(t, f, restored.ID), "restored", "f")
			if err := f.Destroy(t.Context(), restored.ID); err != nil {
				t.Fatal(err)
			}
			step(t, "save the files", func() (err error) {
				m, err = f.Save(t.Context(), spec.ID, store, "r/", SaveOptions{RootOnly: true})
				return err
			})
			step(t, "start from them", func() error { _, err := f.Restore(t.Context(), restored, store, m); return err })
			defer f.Destroy(t.Context(), restored.ID)
			checkTmpOnDisk(t, realFCGuest(t, f, restored.ID), "from the files", "")
		})
	}
}
