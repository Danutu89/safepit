// Package snapshot stores sandbox snapshots: Firecracker memory + vmstate +
// rootfs diff in production, a tarball of the workdir for the local runtime.
// Blobs are addressed by key ("sandboxes/<id>/<snap>/mem"); a manifest ties
// them together.
package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// ErrNotFound is returned for a missing key.
var ErrNotFound = errors.New("snapshot: not found")

// ErrNotImplemented marks backends that are stubs in this skeleton.
var ErrNotImplemented = errors.New("snapshot: backend not implemented yet")

// SnapshotStore is a blob store for snapshot parts.
type SnapshotStore interface {
	Put(ctx context.Context, key string, r io.Reader) (int64, error)
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Stat(ctx context.Context, key string) (Info, error)
	Delete(ctx context.Context, key string) error
	List(ctx context.Context, prefix string) ([]Info, error)
}

// LocalPather is implemented by stores that keep blobs on a local disk.
// Firecracker restores memory with MAP_PRIVATE from a local file, so a node
// pulls remote blobs into its disk cache and hands the path to the VMM.
type LocalPather interface {
	LocalPath(key string) (string, error)
}

// SharedReporter is implemented by stores shared between nodes (S3): a
// node with a shared store can restore a snapshot written by another node.
type SharedReporter interface {
	Shared() bool
}

// Info describes a stored blob.
type Info struct {
	Key     string    `json:"key"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
}

// Manifest describes one snapshot.
type Manifest struct {
	SandboxID string    `json:"sandbox_id"`
	Runtime   string    `json:"runtime"`
	Template  string    `json:"template"`
	CreatedAt time.Time `json:"created_at"`
	// Format is 0 for manifests with whole blobs only, FormatBlocks or
	// FormatPacks when Blocks names parts, FormatSealed for one that is sealed. A
	// node refuses a format above its own.
	Format int `json:"format,omitempty"`
	// Parts maps a part name (mem, vmstate, rootfs, workdir.tar) to its key.
	Parts map[string]string `json:"parts"`
	// Blocks maps the parts kept as block lists to the key of the list. They
	// are not in Parts, so a node of the earlier format finds no part to
	// restore instead of a list it would take for the file.
	Blocks map[string]string `json:"blocks,omitempty"`
	// Firecracker-only: a snapshot only restores on hosts with the same
	// cpu_template (e.g. T2/T2S on Intel) and a compatible VMM version.
	CPUTemplate        string `json:"cpu_template,omitempty"`
	FirecrackerVersion string `json:"firecracker_version,omitempty"`
	MemoryMiB          int    `json:"memory_mib,omitempty"`
	VCPUs              int    `json:"vcpus,omitempty"`
	DiskMiB            int    `json:"disk_mib,omitempty"`
	// RootOnly: the files without the memory. A sandbox boots from them.
	RootOnly bool `json:"root_only,omitempty"`
	// NoTemplate: they are a whole system (an imported image), and not changes
	// to that of the template.
	NoTemplate bool `json:"no_template,omitempty"`
	// StartedOnFiles (gVisor): the sandbox of the checkpoint, or one that it
	// comes from, was started from a root-only snapshot. Restoring depends on it.
	StartedOnFiles bool `json:"started_on_files,omitempty"`
	// Run is there when the snapshot is sealed: all of its parts have it.
	Run string `json:"run,omitempty"`
}

// PutManifest writes m under prefix + "manifest.json". With block lists,
// the blocks that the lists it replaced named and no list names now are
// then deleted; a failure there leaves them for the next sweep.
func PutManifest(ctx context.Context, s SnapshotStore, prefix string, m *Manifest) error {
	key := prefix + "manifest.json"
	var b []byte
	var err error
	if v, ok := s.(*Sealed); ok {
		if b, err = v.encodeManifest(key, m); err == nil {
			_, err = v.s.Put(ctx, key, bytesReader(b))
		}
	} else if b, err = json.MarshalIndent(m, "", "  "); err == nil {
		_, err = s.Put(ctx, key, bytesReader(b))
	}
	if err != nil {
		return err
	}
	if sw, ok := s.(Sweeper); ok && len(m.Blocks) > 0 {
		_ = sw.Sweep(ctx, prefix)
	}
	return nil
}

// maxManifest bounds what GetManifest reads into memory: a manifest is a few
// hundred bytes.
const maxManifest = 1 << 20

// GetManifest reads prefix + "manifest.json". Every node with access to a
// shared store can write there, so a manifest may name only the blobs of its
// own snapshot, those under prefix. A sealed one needs a Sealed, which takes no
// other.
func GetManifest(ctx context.Context, s SnapshotStore, prefix string) (*Manifest, error) {
	v, sealed := s.(*Sealed)
	if sealed {
		if err := v.under(prefix + "manifest.json"); err != nil {
			return nil, err
		}
		s = v.s
	}
	rc, err := s.Get(ctx, prefix+"manifest.json")
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, maxManifest+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxManifest {
		return nil, fmt.Errorf("snapshot: %smanifest.json is too big", prefix)
	}
	var m Manifest
	if sealed {
		opened, err := v.decodeManifest(prefix+"manifest.json", b)
		if err != nil {
			return nil, fmt.Errorf("snapshot: %smanifest.json: %w", prefix, err)
		}
		m = *opened
	} else if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("snapshot: %smanifest.json: %w", prefix, err)
	} else if m.Format == FormatSealed {
		return nil, fmt.Errorf("snapshot: %smanifest.json: %w", prefix, ErrNeedsKey)
	}
	if m.Runtime == "" || len(m.Parts)+len(m.Blocks) == 0 {
		return nil, fmt.Errorf("snapshot: %smanifest.json is not a manifest", prefix)
	}
	if err := m.checkFormat(prefix); err != nil {
		return nil, err
	}
	for name, key := range m.Parts {
		if clean, err := cleanObjectKey(key); err != nil || clean != key || !strings.HasPrefix(key, prefix) {
			return nil, fmt.Errorf("snapshot: %smanifest.json: part %q is outside the snapshot", prefix, name)
		}
	}
	return &m, nil
}
