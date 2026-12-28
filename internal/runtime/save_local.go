package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

const localPart = "workdir.tar"

// Save implements Saver. There is no memory to leave out.
func (l *Local) Save(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string, opt SaveOptions) (*snapshot.Manifest, error) {
	if opt.Done != nil {
		defer opt.Done()
	}
	in, err := l.get(id)
	if err != nil {
		return nil, err
	}
	m := &snapshot.Manifest{SandboxID: id, Runtime: l.Name(), Template: in.spec.Template, CreatedAt: time.Now().UTC(),
		RootOnly: opt.RootOnly, NoTemplate: in.spec.NoTemplate}
	return m, putTar(ctx, store, m, prefix, localPart, func(w io.Writer) error { return writeTar(w, in.root) })
}

// SaveTree implements Saver: the files of the image are the working directory of
// the sandbox.
func (l *Local) SaveTree(ctx context.Context, dir string, spec Spec, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	m := &snapshot.Manifest{Runtime: l.Name(), Template: spec.Template, CreatedAt: time.Now().UTC(), RootOnly: true, NoTemplate: true}
	return m, putTar(ctx, store, m, prefix, localPart, func(w io.Writer) error { return writeTar(w, dir) })
}

func (l *Local) SnapshotFiles(ctx context.Context, store snapshot.SnapshotStore, m *snapshot.Manifest, dir string, limit int) ([]proto.FileEntry, error) {
	return tarFiles(ctx, store, m.Part(localPart), "", dir, limit)
}

// putTar stores what write makes as the only part of m, and then m.
func putTar(ctx context.Context, store snapshot.SnapshotStore, m *snapshot.Manifest, prefix, part string, write func(io.Writer) error) error {
	if err := addTar(ctx, store, m, prefix, part, write); err != nil {
		return err
	}
	return snapshot.PutManifest(ctx, store, prefix, m)
}

func addTar(ctx context.Context, store snapshot.SnapshotStore, m *snapshot.Manifest, prefix, part string, write func(io.Writer) error) error {
	pr, pw := io.Pipe()
	written := make(chan struct{})
	go func() {
		defer close(written)
		pw.CloseWithError(write(pw))
	}()
	_, err := store.Put(ctx, prefix+part, pr)
	pr.CloseWithError(errors.New("the store takes no more"))
	<-written // it reads files that the caller may delete
	if err != nil {
		return fmt.Errorf("runtime: store %s: %w", part, err)
	}
	if m.Parts == nil {
		m.Parts = map[string]string{}
	}
	m.Parts[part] = prefix + part
	return nil
}

var _ Saver = (*Local)(nil)
