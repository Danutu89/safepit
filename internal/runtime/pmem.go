package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// A read-only layer that all sandboxes of a template share.
//
// <TemplatesDir>/<template>/toolchain.img, an ext4 image, becomes a virtio-pmem
// device: the VMM maps the file, and the guest reads those pages of the host's
// page cache itself (DAX), with no copy in its own memory. Its agent mounts it on
// /opt/safepit-toolchain (internal/guest/toolchain.go).
//
// Each jail has a hard link to the one file, so all VMs share its pages. The file
// stays the node's and nobody may write it. A VM can't run on another file than it
// was started with, so a snapshot names the content of its own, and restores
// nowhere else.

const (
	toolchainFile = "toolchain.img"
	toolchainID   = "toolchain"
)

type fcPmem struct {
	ID         string `json:"id"`
	PathOnHost string `json:"path_on_host"`
	RootDevice bool   `json:"root_device"`
	ReadOnly   bool   `json:"read_only"`
}

// toolchainImage is the file that a new VM for spec gets, or "".
func (f *Firecracker) toolchainImage(spec Spec) string {
	if f.TemplatesDir == "" || spec.NoTemplate || !f.hasLiveDevices() {
		return ""
	}
	p := filepath.Join(f.TemplatesDir, templateName(spec), toolchainFile)
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p // who opens it says what is wrong
}

// toolchainID is what tells this node that the file is still the same one.
func (f *Firecracker) toolchainID(spec Spec) string {
	p := f.toolchainImage(spec)
	if p == "" {
		return ""
	}
	st, err := os.Stat(p)
	if err != nil {
		return err.Error() // the VM does not start either
	}
	return fileVersion(st)
}

func fileVersion(st fs.FileInfo) string {
	return fmt.Sprintf("%d %d %d", st.Size(), st.ModTime().UnixNano(), inode(st))
}

// stageToolchain puts the file of the template, if it has one, in a sandbox's
// directory.
func (f *Firecracker) stageToolchain(l fcLayout, spec Spec) error {
	p := f.toolchainImage(spec)
	if p == "" {
		return nil
	}
	fail := func(err error) error {
		return fmt.Errorf("runtime/firecracker: %s of template %q: %w", toolchainFile, templateName(spec), err)
	}
	st, err := os.Stat(p)
	switch {
	case err != nil:
		return fail(err)
	case !st.Mode().IsRegular() || st.Size() == 0:
		return fail(errors.New("it is empty or not a regular file"))
	case st.Mode().Perm() != 0o444: // the VMM has another user, who only reads it
		if err := os.Chmod(p, 0o444); err != nil {
			return fail(err)
		}
	}
	// A copy would have pages of its own, and take gigabytes for each sandbox.
	if err := os.Link(p, l.hostPath(toolchainFile)); err != nil {
		return fail(fmt.Errorf("it has to be on the file system of the sandboxes: %w", err))
	}
	f.tools.prepare(l.hostPath(toolchainFile))
	return nil
}

// sameToolchain is stageToolchain for a VM from the template snapshot named key,
// which was made with the file of then.
func (f *Firecracker) sameToolchain(l fcLayout, spec Spec, key string) error {
	if f.toolchainImage(spec) == "" {
		return nil
	}
	if err := f.stageToolchain(l, spec); err != nil {
		return err
	}
	// A snapshot from the store is tried under its key and a suffix.
	if now, err := f.warmKey(spec); err != nil || !strings.HasPrefix(key, now) {
		return errors.Join(fmt.Errorf("runtime/firecracker: %s changed since the template snapshot was made", toolchainFile), err)
	}
	return nil
}

// forkToolchain gives a copy the file of its source, which the template may not
// have any more. What is in the jail of a VMM may be anything, so nothing is done
// to it here: the VMM of the copy opens it, in a jail of its own.
func forkToolchain(src, l fcLayout) error {
	err := os.Link(src.hostPath(toolchainFile), l.hostPath(toolchainFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("runtime/firecracker: fork: %w", err)
	}
	return nil
}

// restoreToolchain gives a VM from the snapshot m the file that it ran on, or
// says that this node doesn't have it.
func (f *Firecracker) restoreToolchain(ctx context.Context, l fcLayout, spec Spec, m *snapshot.Manifest) error {
	_, want := cutToolchain(m.FirecrackerVersion)
	if want == "" {
		return nil
	}
	refuse := func(has string) error {
		return fmt.Errorf("runtime/firecracker: the snapshot needs the %s that it was made with (%s), and template %q has %s on this node",
			toolchainFile, want, templateName(spec), has)
	}
	if f.toolchainImage(spec) == "" {
		return refuse("none")
	}
	if err := f.stageToolchain(l, spec); err != nil {
		return err
	}
	has, err := f.tools.of(ctx, l.hostPath(toolchainFile))
	if err != nil {
		return fmt.Errorf("runtime/firecracker: %s: %w", toolchainFile, err)
	}
	if has != want {
		return refuse(has)
	}
	return nil
}

// toolchainDevice is the body of PUT /pmem/toolchain, or nil for a sandbox without
// the file in its directory.
func (f *Firecracker) toolchainDevice(l fcLayout) any {
	if _, err := os.Lstat(l.hostPath(toolchainFile)); err != nil {
		return nil
	}
	return fcPmem{ID: toolchainID, PathOnHost: l.vmmPath(toolchainFile), ReadOnly: true}
}

// toolchainOf names the content of the file that the sandbox id runs on, or that a
// new one for spec would, if there is none with this id. "" is no file.
func (f *Firecracker) toolchainOf(ctx context.Context, id string, spec Spec) (string, error) {
	p := f.toolchainImage(spec)
	if in, err := f.get(id); err == nil {
		p = in.layout.hostPath(toolchainFile)
	}
	if p == "" {
		return "", nil
	}
	return f.tools.ofAny(ctx, p)
}

// ---- What a snapshot says of it ----

// toolchainMark is between the version of Firecracker and the hash of the file in
// Manifest.FirecrackerVersion: both are what a node must have to restore the
// snapshot. An older node takes it for another version and refuses to have such a
// sandbox moved to it.
const toolchainMark = " + " + toolchainFile + " sha256:"

func cutToolchain(version string) (vmm, sum string) {
	vmm, sum, _ = strings.Cut(version, toolchainMark)
	return vmm, sum
}

// withToolchain is the version of Firecracker that a snapshot of in needs, and the
// file.
func (f *Firecracker) withToolchain(in *fcInst) string {
	sum, err := f.tools.ofAny(context.Background(), in.layout.hostPath(toolchainFile))
	if err != nil {
		slog.Error("a snapshot will not restore: what its sandbox runs on can't be read", "sandbox", in.id, "err", err)
		sum = "unknown"
	}
	if sum == "" {
		return in.version(f)
	}
	return in.version(f) + toolchainMark + sum
}

// toolchainSums remembers the hashes of the files by what they are, not by their
// path: every sandbox has a name of its own for the same one.
type toolchainSums struct {
	mu   sync.Mutex
	sums map[string]*toolchainSum
}

type toolchainSum struct {
	mu  sync.Mutex
	sum string
}

// prepare hashes the file at path beside the caller, so that the first snapshot,
// whose VM stands still, finds it done.
func (s *toolchainSums) prepare(path string) {
	in, err := openRegular(path)
	if err != nil {
		return // there is none, or who needs it says why
	}
	go func() {
		defer in.Close()
		_, _ = s.ofFile(context.Background(), in)
	}()
}

func (s *toolchainSums) of(ctx context.Context, path string) (string, error) {
	in, err := openRegular(path)
	if err != nil {
		return "", err
	}
	defer in.Close()
	return s.ofFile(ctx, in)
}

// ofAny is of, and "" when there is no such file.
func (s *toolchainSums) ofAny(ctx context.Context, path string) (string, error) {
	sum, err := s.of(ctx, path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return sum, err
}

func (s *toolchainSums) ofFile(ctx context.Context, in *os.File) (string, error) {
	st, err := in.Stat()
	if err != nil {
		return "", err
	}
	was := fileVersion(st)
	s.mu.Lock()
	if s.sums == nil {
		s.sums = map[string]*toolchainSum{}
	}
	e := s.sums[was]
	if e == nil {
		e = &toolchainSum{}
		s.sums[was] = e
	}
	s.mu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sum == "" {
		sum, err := snapshot.ContentHash(ctx, in)
		if err != nil {
			return "", err
		}
		if st, err = in.Stat(); err != nil || fileVersion(st) != was {
			return "", errors.Join(fmt.Errorf("%s changed while it was read", in.Name()), err)
		}
		e.sum = sum
	}
	return e.sum, nil
}
