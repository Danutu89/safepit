package runtime

import (
	"context"

	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/telemetry"
)

// The methods of the runtimes, each a span named <runtime>.<operation> under the
// operation of the node (docs/METRICS.md, "Traces"). What they do inside has
// spans of its own where it takes time: the disk, the VMM, the snapshot, the
// first answer of the guest.

func specAttrs(spec Spec) []telemetry.Attr {
	return []telemetry.Attr{
		telemetry.String("safepit.sandbox.id", spec.ID), telemetry.String("safepit.template", templateName(spec)),
		telemetry.Int("safepit.vcpus", effectiveVCPUs(spec)), telemetry.Int("safepit.memory_mib", effectiveMemoryMiB(spec)),
		telemetry.Int("safepit.disk_mib", effectiveDiskMiB(spec)),
	}
}

func idAttr(id string) telemetry.Attr { return telemetry.String("safepit.sandbox.id", id) }

// traced runs do in a span of name.
func traced[T any](ctx context.Context, name string, do func(context.Context) (T, error), attrs ...telemetry.Attr) (T, error) {
	ctx, span := telemetry.Start(ctx, name, attrs...)
	v, err := do(ctx)
	span.EndErr(&err)
	return v, err
}

func tracedErr(ctx context.Context, name string, do func(context.Context) error, attrs ...telemetry.Attr) error {
	_, err := traced(ctx, name, func(ctx context.Context) (struct{}, error) { return struct{}{}, do(ctx) }, attrs...)
	return err
}

// made notes on the span of ctx how inst was made, and returns it.
func made(ctx context.Context, inst *Instance, err error, path string) (*Instance, error) {
	if inst != nil {
		if inst.Path == "" {
			inst.Path = path
		}
		telemetry.SpanFrom(ctx).Set(telemetry.String("safepit.create.path", inst.Path))
	}
	return inst, err
}

func manifestAttrs(m *snapshot.Manifest) []telemetry.Attr {
	if m == nil {
		return nil
	}
	return []telemetry.Attr{
		telemetry.Int("safepit.snapshot.parts", len(m.Parts)+len(m.Blocks)), telemetry.Int("safepit.snapshot.format", m.Format),
		telemetry.Int("safepit.memory_mib", m.MemoryMiB), telemetry.Bool("safepit.snapshot.root_only", m.RootOnly),
	}
}

// ---- Firecracker ----

func (f *Firecracker) Create(ctx context.Context, spec Spec) (*Instance, error) {
	return traced(ctx, "firecracker.create", func(ctx context.Context) (*Instance, error) {
		inst, err := f.createVM(ctx, spec)
		return made(ctx, inst, err, "boot")
	}, specAttrs(spec)...)
}

func (f *Firecracker) Pause(ctx context.Context, id string) error {
	return tracedErr(ctx, "firecracker.pause", func(ctx context.Context) error { return f.pauseVM(ctx, id) }, idAttr(id))
}

func (f *Firecracker) Resume(ctx context.Context, id string) error {
	return tracedErr(ctx, "firecracker.resume", func(ctx context.Context) error { return f.resumeVM(ctx, id) }, idAttr(id))
}

func (f *Firecracker) Snapshot(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	return traced(ctx, "firecracker.snapshot", func(ctx context.Context) (*snapshot.Manifest, error) {
		m, err := f.snapshotVM(ctx, id, store, prefix)
		telemetry.SpanFrom(ctx).Set(manifestAttrs(m)...)
		return m, err
	}, idAttr(id))
}

func (f *Firecracker) Hibernate(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	return traced(ctx, "firecracker.hibernate", func(ctx context.Context) (*snapshot.Manifest, error) {
		m, err := f.hibernateVM(ctx, id, store, prefix)
		telemetry.SpanFrom(ctx).Set(manifestAttrs(m)...)
		return m, err
	}, idAttr(id))
}

func (f *Firecracker) Restore(ctx context.Context, spec Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*Instance, error) {
	return traced(ctx, "firecracker.restore", func(ctx context.Context) (*Instance, error) { return f.restoreVM(ctx, spec, store, m) },
		append(specAttrs(spec), manifestAttrs(m)...)...)
}

func (f *Firecracker) Wake(ctx context.Context, spec Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*Instance, error) {
	return traced(ctx, "firecracker.wake", func(ctx context.Context) (*Instance, error) { return f.wakeVM(ctx, spec, store, m) },
		append(specAttrs(spec), manifestAttrs(m)...)...)
}

func (f *Firecracker) Destroy(ctx context.Context, id string) error {
	return tracedErr(ctx, "firecracker.destroy", func(ctx context.Context) error { return f.destroyVM(ctx, id) }, idAttr(id))
}

// Fork copies a running or paused sandbox without the snapshot store (forkVM).
func (f *Firecracker) Fork(ctx context.Context, id string, spec Spec, done func()) (*Instance, error) {
	return traced(ctx, "firecracker.fork", func(ctx context.Context) (*Instance, error) {
		inst, err := f.forkVM(ctx, id, spec, done)
		return made(ctx, inst, err, "fork")
	}, append(specAttrs(spec), telemetry.String("safepit.fork.source.id", id))...)
}

// ---- gVisor ----

func (g *GVisor) Create(ctx context.Context, spec Spec) (*Instance, error) {
	return traced(ctx, "gvisor.create", func(ctx context.Context) (*Instance, error) {
		inst, err := g.createVM(ctx, spec)
		return made(ctx, inst, err, "boot")
	}, specAttrs(spec)...)
}

func (g *GVisor) Pause(ctx context.Context, id string) error {
	return tracedErr(ctx, "gvisor.pause", func(ctx context.Context) error { return g.pauseVM(ctx, id) }, idAttr(id))
}

func (g *GVisor) Resume(ctx context.Context, id string) error {
	return tracedErr(ctx, "gvisor.resume", func(ctx context.Context) error { return g.resumeVM(ctx, id) }, idAttr(id))
}

func (g *GVisor) Snapshot(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	return traced(ctx, "gvisor.checkpoint", func(ctx context.Context) (*snapshot.Manifest, error) {
		m, err := g.snapshotVM(ctx, id, store, prefix)
		telemetry.SpanFrom(ctx).Set(manifestAttrs(m)...)
		return m, err
	}, idAttr(id))
}

func (g *GVisor) Restore(ctx context.Context, spec Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*Instance, error) {
	return traced(ctx, "gvisor.restore", func(ctx context.Context) (*Instance, error) { return g.restoreVM(ctx, spec, store, m) },
		append(specAttrs(spec), manifestAttrs(m)...)...)
}

func (g *GVisor) Destroy(ctx context.Context, id string) error {
	return tracedErr(ctx, "gvisor.destroy", func(ctx context.Context) error { return g.destroyVM(ctx, id) }, idAttr(id))
}

// ---- local ----

func (l *Local) Create(ctx context.Context, spec Spec) (*Instance, error) {
	return traced(ctx, "local.create", func(ctx context.Context) (*Instance, error) {
		inst, err := l.createVM(ctx, spec)
		return made(ctx, inst, err, "boot")
	}, idAttr(spec.ID), telemetry.String("safepit.template", spec.Template))
}

func (l *Local) Destroy(ctx context.Context, id string) error {
	return tracedErr(ctx, "local.destroy", func(ctx context.Context) error { return l.destroyVM(ctx, id) }, idAttr(id))
}
