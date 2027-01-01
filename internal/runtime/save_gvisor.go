package runtime

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

const (
	gvCheckpointPart = "checkpoint.tar"
	// gvUpperPart has what a sandbox changed in its template, as runsc writes it,
	// or a whole system over nothing (Manifest.NoTemplate).
	gvUpperPart = "upper.tar"
	// gvUpperNote makes runsc start a container with that archive in the
	// writable layer of its root. It wants a flag too, see gvInst.args. A
	// checkpoint of such a container is restored only with the same annotation,
	// and with a file there, so the path is the same for every sandbox: in the
	// directory where runsc is run, which is the sandbox's own.
	gvUpperNote = "dev.gvisor.tar.rootfs.upper"
	gvUpperPath = "/proc/self/cwd/" + gvUpperPart
)

func (g *GVisor) templateRoot(spec Spec) string {
	return filepath.Join(g.TemplatesDir, templateName(spec), "rootfs")
}

// Save implements Saver. A full one has the checkpoint, and the changed files
// next to it for SnapshotFiles, with their list.
func (g *GVisor) Save(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string, opt SaveOptions) (_ *snapshot.Manifest, err error) {
	if opt.Done != nil {
		opt.Done = sync.OnceFunc(opt.Done)
		defer opt.Done()
	}
	in, err := g.get(id)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(in.dir, "save-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	upper, ckpt := filepath.Join(dir, "upper"), filepath.Join(dir, "checkpoint")
	if err := g.capture(ctx, in, upper, ckpt, opt); err != nil {
		return nil, err
	}

	// From here on the open files are all it takes: the sandbox may be deleted,
	// with its directory.
	withLayer := opt.RootOnly || !opt.ForFork
	var layer *os.File
	if withLayer {
		if layer, err = openRegular(upper); err != nil {
			return nil, err
		}
		defer layer.Close()
	}
	var parts []*os.File
	defer func() {
		for _, fh := range parts {
			fh.Close()
		}
	}()
	if !opt.RootOnly {
		names, err := os.ReadDir(ckpt)
		if err != nil {
			return nil, err
		}
		for _, e := range names {
			fh, err := openRegular(filepath.Join(ckpt, e.Name()))
			if err != nil {
				return nil, err
			}
			parts = append(parts, fh)
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if opt.Done != nil {
		opt.Done()
	}

	m := g.savedManifest(in.spec)
	m.SandboxID, m.RootOnly = id, opt.RootOnly
	m.StartedOnFiles = in.onFiles && !opt.RootOnly
	m.Parts = map[string]string{}
	var list *tarList
	if withLayer {
		st, err := layer.Stat()
		if err != nil {
			return nil, err
		}
		list = putTarList(ctx, store, prefix, func(w io.Writer) error { return writeTarList(w, io.NewSectionReader(layer, 0, st.Size())) })
		defer list.stop()
		if _, err := store.Put(ctx, prefix+gvUpperPart, layer); err != nil {
			return nil, fmt.Errorf("runtime/gvisor: store the files: %w", err)
		}
		m.Parts[gvUpperPart] = prefix + gvUpperPart
	}
	if !opt.RootOnly {
		if err := addTar(ctx, store, m, prefix, gvCheckpointPart, func(w io.Writer) error { return tarOpenFiles(w, parts) }); err != nil {
			return nil, err
		}
	}
	if list != nil {
		list.addTo(m)
	}
	return m, snapshot.PutManifest(ctx, store, prefix, m)
}

func (g *GVisor) savedManifest(spec Spec) *snapshot.Manifest {
	return &snapshot.Manifest{Runtime: g.Name(), Template: templateName(spec), CreatedAt: time.Now().UTC(),
		VCPUs: spec.VCPUs, MemoryMiB: spec.MemoryMiB, DiskMiB: spec.DiskMiB, NoTemplate: spec.NoTemplate}
}

// capture writes the files of a running sandbox, and its checkpoint, of one and
// the same moment, both in one directory. A sandbox that was paused stays so.
func (g *GVisor) capture(ctx context.Context, in *gvInst, upper, ckpt string, opt SaveOptions) (err error) {
	in.saving.mu.Lock()
	defer in.saving.mu.Unlock()
	if err := g.placeForRoom(ctx, in); err != nil {
		return err
	}
	defer g.endRoom(in, filepath.Dir(ckpt))
	paused, caller := in.saving.paused, ctx
	// runsc only asks for the save. Without it the sentry would go on writing, with
	// the room for that taken back: so a caller that went away is waited for.
	ctx = context.WithoutCancel(ctx)
	if !paused {
		if err := g.pause(ctx, in); err != nil {
			return err
		}
	}
	if err = g.beginRoom(caller, in); err == nil {
		err = g.writeSave(ctx, in, upper, ckpt, opt)
	}
	if lerr := g.lowerLimit(in, filepath.Dir(ckpt)); lerr != nil {
		slog.ErrorContext(ctx, "a sandbox was not resumed after a snapshot", "sandbox", in.id, "err", lerr)
		return errors.Join(err, lerr)
	}
	if !paused {
		ctx, cancel := cleanupContext(ctx)
		defer cancel()
		in.saving.paused = false // for the node it runs, also when this fails
		err = errors.Join(err, g.run(ctx, in.args("resume", in.id)...))
	}
	return err
}

func (g *GVisor) writeSave(ctx context.Context, in *gvInst, upper, ckpt string, opt SaveOptions) error {
	if opt.RootOnly || !opt.ForFork {
		if err := g.run(ctx, in.args("tar", "rootfs-upper", "--file", upper, in.id)...); err != nil {
			return err
		}
	}
	if opt.RootOnly {
		return nil
	}
	if err := os.Mkdir(ckpt, 0o700); err != nil {
		return err
	}
	return g.run(ctx, in.args("checkpoint", "--leave-running", "--image-path", ckpt, in.id)...)
}

// tarOpenFiles is writeTar for files that are open.
func tarOpenFiles(w io.Writer, files []*os.File) error {
	tw := tar.NewWriter(w)
	for _, fh := range files {
		st, err := fh.Stat()
		if err != nil {
			return err
		}
		h, err := tar.FileInfoHeader(st, "")
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.Copy(tw, fh); err != nil {
			return err
		}
	}
	return tw.Close()
}

// SaveTree implements Saver.
func (g *GVisor) SaveTree(ctx context.Context, dir string, spec Spec, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	agent, err := os.Open(filepath.Join(g.templateRoot(spec), guestAgentPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("runtime/gvisor: %w: %w", &NoTemplateError{templateName(spec)}, err)
	}
	if err != nil {
		return nil, fmt.Errorf("runtime/gvisor: %w", err)
	}
	defer agent.Close()
	if err := completeSystem(dir, agent, nil); err != nil {
		return nil, err
	}
	m := g.savedManifest(spec)
	m.RootOnly, m.NoTemplate = true, true
	pr, pw := io.Pipe()
	list := putTarList(ctx, store, prefix, func(w io.Writer) error {
		defer pr.Close()
		return writeTarList(w, pr)
	})
	defer list.stop()
	if err := addTar(ctx, store, m, prefix, gvUpperPart, func(w io.Writer) error {
		err := tarSystem(alsoTo{w, pw}, dir)
		pw.CloseWithError(err)
		return err
	}); err != nil {
		return nil, err
	}
	list.addTo(m)
	return m, snapshot.PutManifest(ctx, store, prefix, m)
}

func (g *GVisor) SnapshotFiles(ctx context.Context, store snapshot.SnapshotStore, m *snapshot.Manifest, dir string, limit int) ([]proto.FileEntry, error) {
	below := ""
	if !m.NoTemplate {
		below = g.templateRoot(Spec{Template: m.Template})
	}
	return listedFiles(ctx, store, m.Part(gvUpperList), m.Part(gvUpperPart), below, dir, limit)
}

// startFrom starts a sandbox with the files of a root-only snapshot.
func (g *GVisor) startFrom(ctx context.Context, spec Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*Instance, error) {
	key := m.Part(gvUpperPart)
	if key == "" {
		return nil, errors.New("runtime/gvisor: manifest is missing " + gvUpperPart)
	}
	upper := func(in *gvInst) string { return filepath.Join(in.dir, gvUpperPart) }
	inst, err := g.launch(ctx, spec, func(in *gvInst) error {
		in.onFiles = true
		if err := fetchBlob(ctx, store, key, upper(in)); err != nil {
			return fmt.Errorf("runtime/gvisor: fetch the files: %w", err)
		}
		return g.writeBundle(in)
	}, func(in *gvInst) error { return g.start(ctx, in) })
	if err != nil {
		return nil, err
	}
	// It was read. What can't be removed goes with the sandbox.
	if in, err := g.get(spec.ID); err == nil {
		_ = os.Remove(upper(in))
	}
	return inst, nil
}

// fetchBlob puts a blob in the file dst, the same file where the store has it on
// this disk: who gets it only reads it.
func fetchBlob(ctx context.Context, store snapshot.SnapshotStore, key, dst string) error {
	if lp, ok := store.(snapshot.LocalPather); ok {
		if p, err := lp.LocalPath(key); err == nil && os.Link(p, dst) == nil {
			return nil
		}
	}
	rc, err := store.Get(ctx, key)
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, rc)
	return errors.Join(err, out.Close())
}

// tarSystem archives the directory of a whole system, with the owners and the
// hard links that writeTar does not need. Devices are left out: a sandbox has
// its own /dev.
func tarSystem(w io.Writer, root string) error {
	tw := tar.NewWriter(w)
	type fileID struct{ dev, ino uint64 }
	seen := map[fileID]string{}
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		// runsc finds the parent of an entry by its name, with the slash.
		name := "./" + filepath.ToSlash(rel)
		if rel == "." {
			name = "./"
		} else if info.IsDir() {
			name += "/"
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && info.Mode().IsRegular() && st.Nlink > 1 {
			id := fileID{uint64(st.Dev), uint64(st.Ino)}
			if first, ok := seen[id]; ok {
				h, err := tar.FileInfoHeader(info, "")
				if err != nil {
					return err
				}
				h.Typeflag, h.Name, h.Linkname, h.Size = tar.TypeLink, name, first, 0
				return tw.WriteHeader(h)
			}
			seen[id] = name
		}
		return tarNamed(tw, name, p, info)
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

var _ Saver = (*GVisor)(nil)
