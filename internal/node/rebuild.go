package node

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// A rebuild gives a sandbox the system that its template has now, and lets it
// keep its id, settings and the files of proto.RebuildKeeps. The new system
// starts beside the old one, under another ID in the runtime, gets the files,
// and only then takes its place: until that moment a failure costs nothing but
// a restart of the sandbox's programs.

const (
	errRebuilding = publicError("the sandbox is being rebuilt: wait until that is over")
	errNoRebuild  = publicError("the local runtime has no images: there is nothing to rebuild a sandbox from")
	errNoTemplate = conflictError("the sandbox runs an imported image: a rebuild would put the system of a template in its place")
)

// keepError is a path that can't be kept.
type keepError struct{ path, why string }

func (e *keepError) Error() string { return fmt.Sprintf("keep %q: %s", e.path, e.why) }

// rebuildTimeout is for the whole of it, most of which is copying.
const rebuildTimeout = 2 * time.Hour

const measureTimeout = 10 * time.Minute

type rebuild struct {
	cancel context.CancelFunc
	done   chan struct{}
	copied atomic.Int64

	mu sync.Mutex
	st proto.Rebuild
}

func (r *rebuild) step(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.st.Step = s
}

// view is nil for a sandbox that was never rebuilt.
func (r *rebuild) view() *proto.Rebuild {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.st
	st.CopiedBytes = r.copied.Load()
	return &st
}

// rebuilding returns the rebuild that runs now, or nil.
func (e *entry) rebuilding() *rebuild {
	r := e.rebuilds.Load()
	if r == nil {
		return nil
	}
	select {
	case <-r.done:
		return nil
	default:
		return r
	}
}

// stopRebuild ends a rebuild that runs, for a sandbox that has to go.
func (e *entry) stopRebuild(ctx context.Context) error {
	r := e.rebuilding()
	if r == nil {
		return nil
	}
	r.cancel()
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// vm is the sandbox's ID in the runtime: its own, or the other one of the two
// after an odd number of rebuilds.
func (e *entry) vm() string { return e.vmID.Load().(string) }

// otherVM is the runtime ID that a sandbox gets when it has vm now. No sandbox's
// own id has a '-'.
func otherVM(id, vm string) string {
	if vm == id {
		return id + "-b"
	}
	return id
}

// cleanKeep returns the paths to keep, none of them inside another.
func cleanKeep(more []string) ([]string, error) {
	keep := slices.Clone(proto.RebuildKeeps)
	for _, p := range more {
		c := path.Clean(p)
		switch {
		case !path.IsAbs(p):
			return nil, &keepError{p, "want an absolute path"}
		case strings.ContainsRune(p, 0):
			return nil, &keepError{p, "it has a NUL character"}
		}
		for _, no := range []string{"/proc", "/sys", "/dev", "/run"} {
			if within(c, no) {
				return nil, &keepError{p, "it is not on the disk"}
			}
		}
		for _, agent := range []string{"/sbin/guest-agent", "/usr/sbin/guest-agent"} {
			if within(agent, c) {
				return nil, &keepError{p, "it has the system that a rebuild replaces"}
			}
		}
		keep = append(keep, c)
	}
	slices.Sort(keep)
	var out []string
	for _, p := range slices.Compact(keep) {
		if !slices.ContainsFunc(out, func(dir string) bool { return within(p, dir) }) {
			out = append(out, p)
		}
	}
	return out, nil
}

func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// Rebuild starts a rebuild and returns. NodeSandbox.Rebuild tells how it goes;
// meanwhile the sandbox takes no other calls but a delete, which stops it.
func (n *Node) Rebuild(id string, req proto.RebuildRequest) (*proto.NodeSandbox, error) {
	if n.cfg.Runtime.Name() == "local" {
		return nil, errNoRebuild
	}
	keep, err := cleanKeep(req.Keep)
	if err != nil {
		return nil, err
	}
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	if st := e.state.get(); st == proto.StateError { // see stuck
		e.op.Unlock()
		return nil, publicError("sandbox is " + st)
	}
	if !e.suspendedAt.IsZero() {
		e.op.Unlock()
		return nil, errSuspended
	}
	if err := e.mayStart(); err != nil {
		e.op.Unlock()
		return nil, err
	}
	if e.pausedBy == proto.PausedByUser { // it has to run for that
		e.op.Unlock()
		return nil, errPausedByUser
	}
	if e.spec.NoTemplate {
		e.op.Unlock()
		return nil, errNoTemplate
	}
	if err := n.refuseWhileRun(context.Background(), e); err != nil {
		e.op.Unlock()
		return nil, err
	}
	return n.startRebuild(e, "", func(ctx context.Context, r *rebuild) error { return n.rebuild(ctx, e, keep, r) }), nil
}

// startRebuild runs do beside the caller, who holds e.op and gives it away.
func (n *Node) startRebuild(e *entry, kind string, do func(context.Context, *rebuild) error) *proto.NodeSandbox {
	ctx, cancel := context.WithTimeout(context.Background(), rebuildTimeout)
	r := &rebuild{cancel: cancel, done: make(chan struct{}), st: proto.Rebuild{Kind: kind, State: proto.RebuildRunning, StartedAt: time.Now()}}
	e.rebuilds.Store(r)
	if n.isClosing() { // Close may have looked before the line above
		cancel()
	}
	go func() {
		defer e.op.Unlock()
		defer cancel()
		err := do(ctx, r)
		e.touch()
		now := time.Now()
		// Who sees the end may call the sandbox: both change under the lock.
		r.mu.Lock()
		defer r.mu.Unlock()
		r.st.EndedAt = &now
		if err != nil {
			r.st.State, r.st.Error = proto.RebuildFailed, n.rebuildError(e, err)
		} else {
			r.st.State, r.st.Step = proto.RebuildDone, ""
		}
		close(r.done)
	}()
	return n.view(e)
}

// rebuildError is what the client may know of err; the log has all of it.
func (n *Node) rebuildError(e *entry, err error) string {
	n.log.Error("rebuild failed", "sandbox", e.id, "err", err)
	return shownError(err)
}

// shownError is what a client may know of the error of something that went on
// beside its request.
func shownError(err error) string {
	var pub publicError
	var noTemplate *runtime.NoTemplateError
	var slow *runtime.StartTimeoutError
	var shrink *runtime.ShrinkError
	switch {
	case errors.As(err, &shrink):
		return shrink.Error()
	case errors.Is(err, context.Canceled):
		return "it was stopped"
	case errors.As(err, &pub):
		return pub.Error()
	case errors.As(err, &noTemplate):
		return noTemplate.Error()
	case errors.As(err, &slow):
		return slow.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "it took too long"
	}
	return "internal error; the log of the node has it"
}

// rebuild does it all. Caller holds e.op.
func (n *Node) rebuild(ctx context.Context, e *entry, keep []string, r *rebuild) error {
	r.step("waking the sandbox")
	if err := n.ensureRunning(ctx, e); err != nil {
		return err
	}
	r.step("measuring the files")
	size, err := n.measure(ctx, e, keep)
	if err != nil {
		return err
	}
	if err := n.roomForAnother("a rebuild", e, size); err != nil {
		return err
	}
	grown, err := n.roomToGrow(e, nextSize(e))
	if err != nil {
		return err
	}
	defer grown()
	// A node that stops in the middle leaves no VM that the next one adopts:
	// whichever it is, it would not have what the sandbox should.
	if err := n.unkeep(e); err != nil {
		return err
	}
	defer n.keep(e) // the old one or the new one, as it ends
	// The new one first: an image that doesn't start then costs nothing.
	r.step("starting the new image")
	next, err := n.stage(ctx, e, n.cfg.Runtime.Create)
	if err != nil {
		return err
	}
	if err := n.diskRoom(size); err != nil { // without what the image took
		n.discard(next)
		return err
	}
	r.step("stopping the programs")
	err = n.stopPrograms(ctx, e)
	if err == nil {
		r.step("copying the files")
		err = n.moveFiles(ctx, e, next, keep, r)
	}
	if err == nil {
		r.step("starting the services")
		err = n.introduce(ctx, e, next)
	}
	if err != nil {
		n.discard(next)
		n.startServices(e)
		return err
	}
	n.replaceBy(e, next)
	n.log.InfoContext(ctx, "rebuilt", "sandbox", e.id, "template", e.spec.Template)
	return nil
}

// spareDisk is how much of the machine's disk a rebuild leaves free: a sandbox
// that can't write to its disk, the old one or a neighbour, breaks.
const spareDisk = 4 << 30

// diskRoom returns an error unless size more bytes fit on the machine's disk.
func (n *Node) diskRoom(size int64) error { return n.diskRoomFor("a rebuild", size) }

func (n *Node) diskRoomFor(what string, size int64) error {
	rt, ok := n.cfg.Runtime.(runtime.Roomer)
	if !ok {
		return nil
	}
	room, err := rt.Room()
	if err != nil {
		return err
	}
	if room.DiskBytes < size+spareDisk {
		return publicError(fmt.Sprintf("the disk of the server is too full: %s needs %d MiB free, for a second copy of the files, and there are %d MiB",
			what, (size+spareDisk)>>20, room.DiskBytes>>20))
	}
	return nil
}

// roomForAnother returns an error unless e could run twice on this machine, with
// size bytes of files: its old and new system do for a while, and the kernel
// may choose the old one when memory runs out.
func (n *Node) roomForAnother(what string, e *entry, size int64) error {
	if err := n.diskRoomFor(what, size); err != nil {
		return err
	}
	rt, ok := n.cfg.Runtime.(runtime.Roomer)
	if !ok {
		return nil
	}
	room, err := rt.Room()
	if err != nil {
		return err
	}
	if need := e.spec.Resized(nextSize(e)).MemoryBytes(); room.MemoryBytes >= 0 && room.MemoryBytes < need {
		return publicError(fmt.Sprintf("the server has too little free memory: %s needs %d MiB, for a second system beside the old one, and there are %d MiB",
			what, need>>20, room.MemoryBytes>>20))
	}
	return nil
}

// stage starts a sandbox from e's template that knows nothing yet: no
// environment, no files, and its services wait. The caller has to discard it or
// let e be replaced by it.
//
// It has the size that e waits for. start is the runtime's Create, or stands in
// for it.
func (n *Node) stage(ctx context.Context, e *entry, start func(context.Context, runtime.Spec) (*runtime.Instance, error)) (*entry, error) {
	next := n.newEntry(otherVM(e.id, e.vm()), e.policy)
	next.proxy = e.proxy // its CA, credentials and counters go on
	next.out = e.out
	next.meter = nil // e counts them
	if err := n.startProxy(next); err != nil {
		return nil, err
	}
	spec := e.spec.Resized(nextSize(e))
	spec.ID, spec.Name = next.id, e.id
	spec.Env, spec.HoldStart = nil, true
	spec.EgressAddr = next.egressAddr
	if _, err := start(ctx, spec); err != nil {
		n.discard(next)
		return nil, err
	}
	next.setSpec(spec)
	sctx, cancel := context.WithTimeout(ctx, firstCallTimeout)
	defer cancel()
	st, err := next.guestCli.Status(sctx)
	if err == nil && st.StartHooks != proto.StartHooksPending {
		err = publicError(fmt.Sprintf("the image of the template %q is older than this server: build and install it again", spec.Template))
	}
	if err != nil {
		n.discard(next)
		return nil, err
	}
	return next, nil
}

// discard destroys a sandbox that no entry of the node stands for. What fails
// is tried again for a while; the next start of the node clears the rest.
func (n *Node) discard(x *entry) {
	try := func() error {
		ctx, cancel := detach(context.Background())
		defer cancel()
		if err := n.cfg.Runtime.Destroy(ctx, x.vm()); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			return err
		}
		return nil
	}
	x.guestRT.CloseIdleConnections()
	n.stopProxy(x)
	err := try()
	if err == nil {
		return
	}
	n.log.Error("a rebuild or a restore left a sandbox in the runtime", "vm", x.vm(), "err", err)
	go func() {
		for range 10 {
			time.Sleep(30 * time.Second)
			if n.isClosing() || try() == nil {
				return
			}
		}
	}()
}

// stopScript ends every program of a sandbox but its agent: files are copied
// while nobody writes them. The first line keeps it from ever doing that to a
// machine that isn't a sandbox. The agent is the parent of what it runs; its name
// says nothing, and without it the VM powers off, which ends the sandbox. Only
// threads of the kernel are in group 0.
const stopScript = `[ "$(cat /proc/1/comm)" = guest-agent ] || { echo "process 1 is not the agent of a sandbox" >&2; exit 1; }
stat() { # sets name, state, ppid and pgrp of process $1
	{ read -r line < "/proc/$1/stat"; } 2>/dev/null || return 1
	name=${line#*\(}; name=${name%\)*}
	set -- ${line##*\) }
	state=$1 ppid=$2 pgrp=$3
}
stat $$ || exit 1
own=$pgrp agent=$ppid
stat "$agent" || exit 1
[ "$agent" -eq 1 ] || [ "$ppid" -eq 1 ] || { echo "process $agent is not the agent of a sandbox" >&2; exit 1; }
all() { # sends $1 to all of them; fails when there was none
	some=1
	for d in /proc/[0-9]*; do
		p=${d#/proc/}
		stat "$p" || continue
		[ "$p" -ne 1 ] && [ "$p" -ne "$agent" ] && [ "$pgrp" -ne 0 ] && [ "$pgrp" -ne "$own" ] && [ "$state" != Z ] || continue
		some=0
		last="$p ($name)"
		kill "-$1" "$p" 2>/dev/null
	done
	return "$some"
}
all TERM || exit 0
i=0
while [ "$i" -lt 100 ]; do sleep 0.1; all 0 || exit 0; i=$((i + 1)); done
i=0
while [ "$i" -lt 50 ]; do all KILL || exit 0; sleep 0.1; i=$((i + 1)); done
echo "process $last does not end" >&2
exit 1`

// stopPrograms ends what runs in e.
func (n *Node) stopPrograms(ctx context.Context, e *entry) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	res, err := e.guestCli.Exec(ctx, proto.ExecRequest{Shell: n.stopScript, Cwd: "/"})
	if err != nil {
		return fmt.Errorf("stop the programs: %w", err)
	}
	if res.ExitCode != 0 {
		return publicError("the programs of the sandbox could not be stopped: " + brief(cmp.Or(res.Stderr, res.Error)))
	}
	return nil
}

// startServices starts the template's services again in a sandbox that stays
// after all, as its agent did when it was new.
func (n *Node) startServices(e *entry) {
	ctx, cancel := detach(context.Background())
	defer cancel()
	res, err := e.guestCli.Exec(ctx, proto.ExecRequest{Cwd: "/", Shell: `for h in /etc/safepit/start.d/*; do
	if [ -f "$h" ] && [ -x "$h" ]; then "$h" </dev/null >/dev/null 2>&1; fi
done`})
	if err != nil || res.ExitCode != 0 {
		n.log.WarnContext(ctx, "services not started again after a failed rebuild", "sandbox", e.id, "exit", res.ExitCode, "err", err)
	}
}

// existing leaves of a script's arguments those that exist.
const existing = `n=$#
for p do if [ -e "$p" ] || [ -L "$p" ]; then set -- "$@" "$p"; fi; done
shift "$n"
`

// measure returns how much disk the kept paths take in e. Files may come and go
// meanwhile, so what du complains about doesn't matter.
func (n *Node) measure(ctx context.Context, e *entry, keep []string) (int64, error) {
	cmd := n.scriptFor(existing+`[ "$#" -gt 0 ] || exit 0
du -skxc -- "$@" 2>/dev/null | tail -n 1`, keep)
	res, err := e.guestCli.Exec(ctx, proto.ExecRequest{Cmd: cmd, Cwd: "/", TimeoutMs: int(measureTimeout.Milliseconds())})
	if err != nil {
		return 0, fmt.Errorf("measure the files: %w", err)
	}
	if strings.TrimSpace(res.Stdout) == "" && res.ExitCode == 0 {
		return 0, nil // none of them exists
	}
	kb, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(res.Stdout), "total")), 10, 64)
	if err != nil || kb < 0 || kb > 1<<40 {
		return 0, publicError("the files could not be measured: " + brief(cmp.Or(res.Stderr, res.Error)))
	}
	return kb << 10, nil
}

// scriptFor is the command that runs script with the kept paths as arguments.
func (n *Node) scriptFor(script string, keep []string) []string {
	cmd := []string{"/bin/sh", "-c", n.packPrefix + script, "sh"}
	for _, p := range keep {
		cmd = append(cmd, "."+p)
	}
	return cmd
}

// packScript writes a tar of its arguments that exist, in base64: the events of
// an exec carry text. It is an exec, and not a call of its own, because agents
// of every age know it. The empty --files-from allows an archive of nothing.
const packScript = existing + `exec 3>&1
code=$({ { tar --create --file=- --sparse --one-file-system --numeric-owner --acls --xattrs '--xattrs-include=*' --files-from=/dev/null -- "$@"; echo "$?" >&4; } | base64 -w 0 >&3; } 4>&1)
exit "${code:-1}"`

// moveFiles copies the kept paths from e to next.
func (n *Node) moveFiles(ctx context.Context, e, next *entry, keep []string, r *rebuild) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := n.scriptFor(packScript, keep)
	pr, pw := io.Pipe()
	unpacked := make(chan error, 1)
	go func() {
		tar := base64.NewDecoder(base64.StdEncoding, pr)
		err := unlimited(next).Import(ctx, &countReader{r: tar, n: &r.copied, check: func() error {
			err := n.diskRoom(0)
			if err != nil {
				cancel(err)
			}
			return err
		}})
		pr.CloseWithError(cmp.Or(err, io.ErrClosedPipe))
		if err != nil {
			cancel(err) // the packing
		}
		unpacked <- err
	}()
	var stderr strings.Builder
	code, err := unlimited(e).ExecStream(ctx, proto.ExecRequest{Cmd: cmd, Cwd: "/", TimeoutMs: int(rebuildTimeout.Milliseconds())}, func(ev proto.ExecEvent) {
		switch ev.Type {
		case "stdout":
			_, _ = io.WriteString(pw, ev.Data) // what the reader has to say comes from unpacked
		case "stderr", "error":
			if stderr.Len() < 4<<10 {
				stderr.WriteString(ev.Data)
			}
		}
	})
	packed := err
	if err == nil && code != 0 {
		packed = publicError("the files could not be read: " + brief(stderr.String()))
	}
	pw.CloseWithError(cmp.Or(packed, io.EOF))
	err = <-unpacked
	if full := publicError(""); errors.As(context.Cause(ctx), &full) {
		return full
	}
	var se *guest.StatusError
	if errors.As(err, &se) && (packed == nil || errors.Is(packed, context.Canceled)) {
		return publicError("the files could not be written in the new image: " + brief(se.Message))
	}
	return cmp.Or(packed, err)
}

// introduce makes next e's sandbox, in all but the node's books: the CA, the
// agent sessions and then the environment, with which its services start.
func (n *Node) introduce(ctx context.Context, e, next *entry) error {
	if err := n.pullAuth(ctx, e, false); err != nil {
		return err
	}
	return n.introduceWith(ctx, e, next)
}

// introduceWith is introduce with the sessions that e's guest had when it was
// last asked.
func (n *Node) introduceWith(ctx context.Context, e, next *entry) error {
	next.auth, next.authOut = maps.Clone(e.auth), len(e.auth) > 0
	if err := cmp.Or(n.writeCACert(ctx, next), n.writePlaceholders(ctx, next, firstCallTimeout)); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, firstCallTimeout)
	defer cancel()
	if err := n.pushAuth(ctx, next); err != nil {
		return err
	}
	return next.guestCli.SetEnv(ctx, guestEnvFor(e))
}

// replaceBy puts next in the place of e's sandbox, which goes.
func (n *Node) replaceBy(e, next *entry) {
	old := n.newEntry(e.vm(), e.policy)
	old.meter = nil
	old.proxy, old.proxySrv, old.proxyLn = e.proxy, e.proxySrv, e.proxyLn
	e.vmID.Store(next.vm())
	e.guestRT.CloseIdleConnections() // they lead to the old one
	e.proxySrv, e.proxyLn, e.egressAddr = next.proxySrv, next.proxyLn, next.egressAddr
	was, back, why := e.spec.Size(), next.spec.Revert, proto.ResizedRequest
	if e.spec.Revert != nil && back == nil && next.spec.Size() == ownSize(e.spec) {
		why = proto.ResizedRevert
	}
	spec := e.spec.Resized(next.spec.Size())
	spec.Revert = back
	spec.ID, spec.Name, spec.EgressAddr = next.spec.ID, next.spec.Name, next.egressAddr
	e.setSpec(spec)
	e.reverting = revertWatch{}
	n.tellSize(context.Background(), e, was, why)
	e.auth, e.authOut = next.auth, next.authOut
	n.guestTold(e, nil)
	next.guestRT.CloseIdleConnections()
	n.discard(old)
	n.log.Info("rebuilt", "sandbox", e.id, "template", e.spec.Template, "vcpus", e.spec.VCPUs, "memory_mib", e.spec.MemoryMiB, "disk_mib", e.spec.DiskMiB)
}

// unlimited is a client for as much output as the guest has.
func unlimited(e *entry) *guest.Client {
	return &guest.Client{Base: "http://guest", HTTP: &http.Client{Transport: staysHere{e.guestRT}}}
}

// countReader counts what is read, and asks check now and then whether to go on.
type countReader struct {
	r     io.Reader
	n     *atomic.Int64
	check func() error
	next  int64 // the count at which to ask again
}

func (c *countReader) Read(p []byte) (int, error) {
	if c.n.Load() >= c.next {
		if err := c.check(); err != nil {
			return 0, err
		}
		c.next = c.n.Load() + 64<<20
	}
	k, err := c.r.Read(p)
	c.n.Add(int64(k))
	return k, err
}

// brief is the end of what a command said, where the reason is.
func brief(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 500 {
		s = "..." + strings.ToValidUTF8(s[len(s)-500:], "")
	}
	return cmp.Or(s, "no reason given")
}
