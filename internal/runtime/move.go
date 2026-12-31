package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// MoveHost is what the snapshot of a sandbox depends on beside its runtime, its
// CPU template and its own files: two nodes compare theirs before a sandbox
// moves from one to the other.
type MoveHost struct {
	// Version is that of the VMM, or of runsc.
	Version string `json:"version,omitempty"`
	// Format is the version of the snapshots of Firecracker, "" when not known.
	Format string `json:"format,omitempty"`
	// Jailed: the disk has another path in a jail, and the snapshot names it.
	Jailed bool `json:"jailed,omitempty"`
	// Image names the content of the template, when the snapshot needs that: for
	// Firecracker that of its toolchain.img (pmem.go).
	Image string `json:"image,omitempty"`
}

// Mover is implemented by runtimes whose sandboxes can move to another node.
type Mover interface {
	// MoveHost describes this node for a sandbox. id is it while it runs here, or
	// "". It fails with a NoTemplateError when its template is not here.
	MoveHost(ctx context.Context, id string, spec Spec) (MoveHost, error)
	// FitsMove returns "", or why this node, which is has, can't take a sandbox
	// from one that is from.
	FitsMove(has, from MoveHost) string
}

// describeTimeout bounds asking a program for its version.
const describeTimeout = 5 * time.Second

// MoveHost implements Mover.
func (f *Firecracker) MoveHost(ctx context.Context, id string, spec Spec) (MoveHost, error) {
	h := MoveHost{Version: f.FirecrackerVersion, Jailed: f.Jailer != ""}
	if in, err := f.get(id); err == nil {
		h.Version = in.version(f)
	}
	// The snapshot has the whole disk. The template is for the next rebuild.
	if !spec.NoTemplate {
		if _, err := os.Stat(f.templateRootfs(spec)); err != nil {
			return h, &NoTemplateError{templateName(spec)}
		}
	}
	var err error
	if h.Image, err = f.toolchainOf(ctx, id, spec); err != nil {
		return h, err
	}
	if h.Version == f.FirecrackerVersion { // else the VMM is one of before an upgrade
		ctx, cancel := context.WithTimeout(ctx, describeTimeout)
		defer cancel()
		if out, err := exec.CommandContext(ctx, f.Binary, "--snapshot-version").Output(); err == nil {
			h.Format = snapshotVersion(string(out))
		}
	}
	return h, nil
}

// snapshotVersion finds the "v8.0.0" in what `firecracker --snapshot-version`
// writes, which may log around it.
func snapshotVersion(out string) string {
	for _, w := range strings.Fields(out) {
		var major, minor, patch int
		if n, _ := fmt.Sscanf(strings.TrimPrefix(w, "v"), "%d.%d.%d", &major, &minor, &patch); n == 3 {
			return fmt.Sprintf("%d.%d.%d", major, minor, patch)
		}
	}
	return ""
}

// FitsMove implements Mover. Firecracker reads the snapshots of its own major
// version up to its own minor one.
func (f *Firecracker) FitsMove(has, from MoveHost) string {
	if has.Jailed != from.Jailed {
		return "one of the two nodes runs Firecracker with the jailer and the other without"
	}
	// A snapshot that is there already says itself what it needs.
	if version, sum := cutToolchain(from.Version); sum != "" {
		from.Version, from.Image = version, sum
	}
	if from.Image != "" && has.Image != from.Image {
		return "its template has another " + toolchainFile + ", or none: have the same one on both nodes"
	}
	if has.Version == from.Version {
		return ""
	}
	var a, b [2]int
	n, _ := fmt.Sscanf(has.Format, "%d.%d", &a[0], &a[1])
	m, _ := fmt.Sscanf(from.Format, "%d.%d", &b[0], &b[1])
	if n == 2 && m == 2 && a[0] == b[0] && a[1] >= b[1] {
		return ""
	}
	return fmt.Sprintf("its %s can't read the snapshots of %s", versionName(has.Version), versionName(from.Version))
}

func versionName(v string) string {
	if v == "" {
		return "a version that is not known"
	}
	return v
}

// MoveHost implements Mover. A checkpoint has the open files of the template by
// their path, size and time, and the guest-agent that runs has to be the same.
func (g *GVisor) MoveHost(ctx context.Context, _ string, spec Spec) (MoveHost, error) {
	var h MoveHost
	ctx, cancel := context.WithTimeout(ctx, describeTimeout)
	defer cancel()
	if out, err := exec.CommandContext(ctx, g.Runsc, "--version").Output(); err == nil {
		h.Version, _, _ = strings.Cut(strings.TrimSpace(string(out)), "\n")
	}
	if spec.NoTemplate {
		return h, nil
	}
	root := g.templateRoot(spec)
	if _, err := os.Stat(root); err != nil {
		return h, &NoTemplateError{templateName(spec)}
	}
	var err error
	h.Image, err = treeID(root)
	return h, err
}

// FitsMove implements Mover.
func (g *GVisor) FitsMove(has, from MoveHost) string {
	switch {
	case has.Version == "" || has.Version != from.Version:
		return fmt.Sprintf("its %s can't read the checkpoints of %s", versionName(has.Version), versionName(from.Version))
	case has.Image != from.Image:
		return "its template is another build: have the same one on both nodes"
	}
	return ""
}

// treeID is a hash of the names, sizes, modes and times of the files under root,
// and of the content of the guest-agent.
func treeID(root string) (string, error) {
	real, err := filepath.EvalSymlinks(root) // WalkDir doesn't follow it
	if err != nil {
		return "", err
	}
	var lines []string
	err = filepath.WalkDir(real, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		if st.Mode()&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(path); err != nil {
				return err
			}
			lines = append(lines, fmt.Sprintf("%q -> %q", path[len(real):], link))
			return nil
		}
		lines = append(lines, fmt.Sprintf("%q %v %d %d", path[len(real):], st.Mode(), st.Size(), st.ModTime().Unix()))
		return nil
	})
	if err != nil {
		return "", err
	}
	slices.Sort(lines)
	h := sha256.New()
	for _, l := range lines {
		fmt.Fprintln(h, l)
	}
	agent, err := os.ReadFile(filepath.Join(real, guestAgentPath))
	if err == nil {
		h.Write(agent)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

var (
	_ Mover = (*Firecracker)(nil)
	_ Mover = (*GVisor)(nil)
)
