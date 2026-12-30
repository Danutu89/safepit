// Package runtime abstracts how a node runs sandboxes. Three
// implementations share one interface:
//
//   - firecracker: NIC-less microVMs over virtio-vsock (production, needs /dev/kvm)
//   - gvisor:      runsc containers (VPS without KVM)
//   - local:       a guest-agent per sandbox on a Unix socket, no isolation
//     (dev and tests on macOS/Linux)
//
// The node never talks to a sandbox except through Dial(port): port 10000
// is the guest-agent control API, 10002 is preview. Egress (10001) goes the
// other way: the runtime wires the guest's proxy settings to Spec.EgressAddr.
package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// ErrNotFound is returned for an unknown sandbox id.
var ErrNotFound = errors.New("runtime: sandbox not found")

// ErrPaused is returned by Dial on a paused sandbox; the node resumes first.
var ErrPaused = errors.New("runtime: sandbox is paused")

// ErrNotImplemented marks runtime stubs in this skeleton.
var ErrNotImplemented = errors.New("runtime: not implemented yet")

// DefaultBootTimeout is how long a guest may take to answer. One boots in about
// a second, but many that start together on a small or busy machine share its
// CPUs, and a VMM that dies ends the wait at once anyway.
const DefaultBootTimeout = time.Minute

// NoTemplateError is a template the gateway knows and this node has no files of.
type NoTemplateError struct{ Name string }

func (e *NoTemplateError) Error() string {
	return fmt.Sprintf("template %q is not installed on the node", e.Name)
}

// StartTimeoutError is a sandbox that was still starting at the limit.
type StartTimeoutError struct{ Limit time.Duration }

func (e *StartTimeoutError) Error() string {
	return fmt.Sprintf("the sandbox did not start within %s", e.Limit)
}

func (e *StartTimeoutError) Unwrap() error { return context.DeadlineExceeded }

// Spec describes a sandbox to boot.
type Spec struct {
	ID string
	// Name is who the guest is: its hostname and SAFEPIT_SANDBOX_ID. The ID when
	// empty; a rebuilt sandbox can have another ID in the runtime.
	Name      string `json:",omitempty"`
	Template  string
	Env       map[string]string
	VCPUs     int // proto.DefaultVCPUs when 0
	MemoryMiB int // proto.DefaultMemoryMiB when 0
	// DiskMiB is the per-sandbox rootfs quota (default 4096 when 0).
	DiskMiB int
	// EgressAddr is the host-side egress proxy for this sandbox, as
	// "tcp:127.0.0.1:port" (local) or a vsock uds path (firecracker).
	EgressAddr string
	// CACert is the egress proxy's CA (PEM), when it intercepts TLS.
	CACert []byte
	// AgentAuth: the guest gets agent sessions, which it keeps in memory. It
	// can't change after Create.
	AgentAuth bool `json:",omitempty"`
	// NoTemplate: the sandbox comes from a snapshot with a whole system in it
	// (Manifest.NoTemplate), and has nothing of its template.
	NoTemplate bool `json:",omitempty"`
	// HoldStart: Create leaves the services of the template for the node's
	// first PUT /v1/env after it.
	HoldStart bool `json:"-"`
	// OwnSnapshot: the snapshot of a Restore or a Wake is this sandbox's alone.
	// The caller leaves it as it is until MemoryLoader says that the sandbox
	// needs it no more, so the guest may run before all of it was read.
	OwnSnapshot bool `json:"-"`
	// Volumes are the disks that outlive it (VolumeKeeper).
	Volumes []Volume `json:",omitempty"`
	// VolumesFrom is the VM that has the volumes now, whose place this one takes.
	// Both have them for a while, and the node says which guest mounts them.
	VolumesFrom string `json:"-"`
	// Services are the host services of the sandbox. Like Next, they are here for
	// the records and the copies of the sandbox; a runtime ignores them.
	Services *proto.NodeServices `json:",omitempty"`
	// Next is the size the node gives the sandbox when it next starts from its
	// disk. It is only kept here, for the records; a runtime ignores it.
	Next *proto.Size `json:",omitempty"`
}

func (s Spec) guestName() string { return cmp.Or(s.Name, s.ID) }

// Instance is a running (or paused) sandbox on this node.
type Instance struct {
	ID        string
	Runtime   string
	StartedAt time.Time
	// GuestTold: Create already gave the guest its environment (with
	// SAFEPIT_SANDBOX_ID), CA and clock.
	GuestTold bool
}

// Runtime runs sandboxes on one node.
type Runtime interface {
	// Name is "firecracker", "gvisor" or "local".
	Name() string
	// Create starts a sandbox. When it or Restore fails, it cleans up; when
	// that fails too, something may still run and Destroy has to try again.
	Create(ctx context.Context, spec Spec) (*Instance, error)
	// Dial opens a stream to a guest port (proto.VsockControlPort, proto.VsockPreviewPort).
	Dial(ctx context.Context, id string, port uint32) (net.Conn, error)
	Pause(ctx context.Context, id string) error
	Resume(ctx context.Context, id string) error
	// Snapshot writes the sandbox's state under prefix in store and returns
	// its manifest. Firecracker pauses the VM for the duration.
	Snapshot(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error)
	// Restore boots a new sandbox (spec.ID) from a snapshot. Fork = Snapshot
	// of the source + Restore under a new id.
	Restore(ctx context.Context, spec Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*Instance, error)
	Destroy(ctx context.Context, id string) error
	// Close destroys every sandbox (node shutdown).
	Close() error
}

// Forker is implemented by runtimes that copy a sandbox on the same node faster
// than with a Snapshot and a Restore.
type Forker interface {
	// Fork boots a copy of the sandbox id as spec.ID, which gets its
	// environment and CA from the node, as after Restore. It calls done once
	// it needs the source no more, which is before the copy answers, and in
	// any case before it returns.
	Fork(ctx context.Context, id string, spec Spec, done func()) (*Instance, error)
}

// Hibernator is implemented by runtimes that can give a sandbox's own files to
// the snapshot store when it hibernates, and take them back when it wakes,
// instead of copying them each way.
type Hibernator interface {
	// Hibernate is Snapshot for a paused sandbox that runs again only after
	// a Wake. It may end the VM before it returns; the node destroys the
	// sandbox once it recorded the snapshot, as after Snapshot. When it fails,
	// the sandbox is still paused, or ExitChecker reports it ended.
	Hibernate(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error)
	// Wake is Restore of a sandbox from its own Hibernate. It may run the
	// guest on the snapshot's files, which are no longer a snapshot then.
	// When it fails with ErrSnapshotUsed, the guest may have run on them.
	Wake(ctx context.Context, spec Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*Instance, error)
}

// SaveOptions says what Save keeps.
type SaveOptions struct {
	// RootOnly leaves out the memory: a sandbox boots from the files, and may
	// have another size.
	RootOnly bool
	// ForFork: it is restored right away and then deleted. What only SnapshotFiles
	// needs is left out.
	ForFork bool
	// Done is called once the sandbox may run and go away: what is left of the
	// work does not need it. It is called before Save returns in any case.
	Done func()
}

// Saver is implemented by runtimes with snapshots that outlive their sandbox and
// are restored any number of times, with Restore. The three have it; it is not
// in Runtime for the sake of the fakes in tests.
type Saver interface {
	// Save writes a snapshot of a sandbox under prefix. The sandbox stands still
	// for as little as possible, and goes on as it was, but the connections to its
	// guest may be gone. A root-only snapshot has what is on the disk: have the
	// guest sync before.
	Save(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string, opt SaveOptions) (*snapshot.Manifest, error)
	// SaveTree writes a root-only snapshot of the directory dir, which has the
	// files of an image. It adds to them what a sandbox needs, with the
	// guest-agent of the template of spec, which the snapshot counts as.
	SaveTree(ctx context.Context, dir string, spec Spec, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error)
	// SnapshotFiles lists a directory of a snapshot without starting anything,
	// by name. It fails with ErrTooManyFiles over limit files, and with an
	// fs.ErrNotExist when there is no such directory.
	SnapshotFiles(ctx context.Context, store snapshot.SnapshotStore, m *snapshot.Manifest, dir string, limit int) ([]proto.FileEntry, error)
}

// ErrTooManyFiles is a directory with more files than SnapshotFiles may list.
var ErrTooManyFiles = errors.New("runtime: the directory has too many files")

// ErrNotDir is a path of SnapshotFiles that is no directory.
var ErrNotDir = errors.New("runtime: not a directory")

// Trimmer is implemented by runtimes whose sandboxes have a disk of their own: a
// file on the host, from which nothing goes away when the guest deletes files.
type Trimmer interface {
	// Trims says that the file gives up the blocks that the guest trims
	// (POST /v1/system/trim).
	Trims() bool
}

// ErrSnapshotUsed is the error of a Wake that failed after the guest may have
// run on the files of its snapshot: resuming that snapshot again could mix
// its memory with a newer disk.
var ErrSnapshotUsed = errors.New("runtime: the guest may have run on its snapshot")

// Resource limit helpers shared by the Firecracker jailer cgroups and the
// gVisor OCI linux.resources: cpu.max is one full period per vCPU, and memory
// includes 64 MiB of VMM/monitoring overhead above the guest's RAM.
func effectiveCPUQuota(spec Spec) int64 {
	return int64(effectiveVCPUs(spec) * fcCgroupCPUPerV)
}

func effectiveMemoryLimitBytes(spec Spec) int64 {
	return int64(effectiveMemoryMiB(spec)+fcCgroupMemExtra) << 20
}

// EgressBinder is implemented by runtimes whose guest reaches the egress
// proxy through a host-side socket the runtime owns (Firecracker: <uds_path>_10001).
type EgressBinder interface {
	EgressListen(id string) (net.Listener, error)
}

// ServiceBinder is implemented by runtimes whose guests can reach services of the
// host.
type ServiceBinder interface {
	// ServiceListen opens the host's end for the sandbox id, which exists, and
	// returns how its guest reaches it (transport.Dial). What an earlier one left
	// is replaced.
	ServiceListen(id string) (ln net.Listener, upstream string, err error)
}

// cleanupTimeout bounds the cleanup of a sandbox.
const cleanupTimeout = 30 * time.Second

// cleanupContext keeps ctx's values but not its cancellation: what a request
// started must also be stopped when its caller hangs up.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// checkID accepts what is safe as a directory name, as an argument of the
// jailer and of runsc and on a kernel command line.
func checkID(id string) error {
	ok := id != "" && len(id) <= 64 && id[0] != '-'
	for _, c := range []byte(id) {
		ok = ok && (c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z')
	}
	if !ok {
		return fmt.Errorf("bad sandbox id %q", id)
	}
	return nil
}
