package node

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/version"
)

// A sandbox with proto.RestartAlways is a service: when its VM is gone, the node
// boots it again on its own disk, with the same id and settings. What was in its
// memory is lost. That takes a runtime.Rebooter, which keeps the disk, and a
// record of what the node knows of the sandbox, encrypted and written like the
// one of a running sandbox (running_store.go):
//
//	<StateDir>/restart/<id>.rec
//
// It exists for as long as the sandbox has the policy, and only if so. The disk is
// safe before the record names it, and the record goes before the disk may. So
// whenever the machine stops, the next node finds the sandbox whole, or not at
// all. A rebuild or a resize puts another disk in its place with one rename of the
// record. While its VM lives, the next node adopts it as any other.
//
// A pause by a client, or of its owner, holds through all of this: such a
// sandbox stays paused, without a VM, and boots when it is resumed.

const (
	servicesDirName = "restart"
	serviceHeader   = "Safepit restart record v1\n"
)

const (
	errNoRestart = serviceError("restart_policy needs a sandbox whose disk outlasts its machine: only the firecracker runtime keeps it, on a node with a data directory")
	errDown      = conflictError("the machine of the sandbox ended while it was paused, so there is no memory to copy: resume it first")
	errDropDown  = conflictError("the sandbox does not run, and without restart_policy it would be lost: wait until it runs, or resume it")
	errRunAndUp  = conflictError("a sandbox that was made to run one command can't have restart_policy always")
)

// serviceError is what this node can't do for a sandbox, whatever its state.
type serviceError string

func (e serviceError) Error() string { return string(e) }

// restartingError refuses a call to a service that is down.
type restartingError struct{ reason string }

func (e *restartingError) Error() string {
	return "the sandbox does not run now and starts again by itself: " + e.reason
}

const (
	// The pause before a restart doubles from restartPause up to
	// maxRestartPause while the sandbox doesn't run for stableAfter at a time.
	restartPause    = time.Second
	maxRestartPause = 5 * time.Minute
	stableAfter     = 10 * time.Minute

	// restartTimeout is for one try, most of which is the start of the guest.
	restartTimeout = 5 * time.Minute
	// restartParallel is how many boot at once, after a restart of the machine
	// for one. They have places of their own: one that never boots holds up no
	// other sandbox.
	restartParallel = 8
	// retryParallel is for those that failed the last time: however many they
	// are, they hold up no healthy one.
	retryParallel = 4
	// lastSyncTimeout is for the guest's last writes before a pause, or when the
	// node stops: then for all guests together.
	lastSyncTimeout = 5 * time.Second
)

// restartDelay is the pause after so many ends in a row.
func restartDelay(failures int) time.Duration {
	if failures <= 0 {
		return 0
	}
	if failures > 10 {
		return maxRestartPause
	}
	return min(restartPause<<(failures-1), maxRestartPause)
}

// service is what a node knows of a sandbox with the policy. Under entry.op.
type service struct {
	restarts int
	reason   string
	at       time.Time // of the last restart

	failures int       // ends in a row
	next     time.Time // not started again before
	since    time.Time // when it began to run; zero when this process adopted it
	// down: paused, and it has no VM.
	down bool
	// held: the runtime keeps the disk of the VM that it has.
	held bool
	// unsaved: the record is out of date, and is written again after retry.
	unsaved bool
	retry   time.Time
	// trying: a boot is under way. In a record it says that the node, or the
	// machine, went down with it.
	trying bool
}

// errStartStopped ends a boot for a pause or a delete.
const errStartStopped = publicError("the start of the sandbox was stopped by a pause or a delete")

// serviceRecord is what starting a service again needs besides its disk. Like the
// record that it has in it, it is read strictly.
type serviceRecord struct {
	runningRecord           // without VM
	Boot          string    `json:"boot_id,omitempty"`
	Restarts      int       `json:"restarts,omitempty"`
	Reason        string    `json:"restart_reason,omitempty"`
	RestartedAt   time.Time `json:"restarted_at"`
	Failures      int       `json:"failures,omitempty"`
	// Waiting: it was down already, for Reason.
	Waiting bool `json:"waiting,omitempty"`
	Trying  bool `json:"trying,omitempty"` // see service.trying
}

// bootID tells one run of the machine from the next, "" where it can't. A
// variable for tests.
var bootID = func() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}

// ---- On disk ----

func (s *hibernateStore) servicesDir() string {
	return filepath.Join(filepath.Dir(s.dir), servicesDirName)
}

func (s *hibernateStore) servicePath(id string) string {
	return filepath.Join(s.servicesDir(), id+recordSuffix)
}

// isService reports whether there is a restart record, whatever is in it.
func (s *hibernateStore) isService(id string) bool {
	_, err := os.Stat(s.servicePath(id))
	return err == nil
}

// listServices lists the records, and removes half-written ones.
func (s *hibernateStore) listServices() ([]string, error) {
	entries, err := os.ReadDir(s.servicesDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), recordTmp) {
			_ = os.Remove(filepath.Join(s.servicesDir(), e.Name()))
		} else if id, ok := strings.CutSuffix(e.Name(), recordSuffix); ok && validRecordID(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (s *hibernateStore) saveService(id string, r *serviceRecord) error {
	if s.err != nil {
		return s.err
	}
	if !validRecordID(id) {
		return fmt.Errorf("sandbox id %q can't name a file", id)
	}
	key, err := s.key(true)
	if err != nil {
		return fmt.Errorf("%s: %w", s.keyPath, err)
	}
	plain, err := json.Marshal(r)
	if err != nil {
		return err
	}
	b, err := sealWith(key, serviceHeader, id, plain)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.servicesDir(), 0o700); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(s.servicesDir())); err != nil {
		return err
	}
	s.step("restart record not written")
	if err := writeDurable(s.servicePath(id), b, func(tmp, dst string) error {
		s.step("restart record in a temporary file")
		return os.Rename(tmp, dst)
	}); err != nil {
		return err
	}
	s.step("restart record written")
	return nil
}

func (s *hibernateStore) dropService(id string) error {
	err := os.Remove(s.servicePath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := syncDir(s.servicesDir()); err != nil {
		return err
	}
	s.step("restart record removed")
	return nil
}

func (s *hibernateStore) readService(key []byte, id string) (*serviceRecord, error) {
	b, err := os.ReadFile(s.servicePath(id))
	if err != nil {
		return nil, err
	}
	plain, err := unsealWith(key, serviceHeader, id, b)
	if err != nil {
		return nil, err
	}
	var r serviceRecord
	dec := json.NewDecoder(bytes.NewReader(plain))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		var v struct {
			Version string `json:"safepit_version"`
		}
		if json.Unmarshal(plain, &v) == nil && v.Version != "" {
			return nil, fmt.Errorf("it was written by Safepit %s, and this one (%s) can't read all of it", v.Version, version.Version)
		}
		return nil, errors.New("the record makes no sense")
	}
	if r.Spec.ID != id && r.Spec.ID != otherVM(id, id) {
		return nil, errors.New("the record makes no sense")
	}
	return &r, nil
}

// ---- The node's side ----

// rebooter is the runtime as a runtime.Rebooter, if this node can have services.
func (n *Node) rebooter() (runtime.Rebooter, error) {
	rb, ok := n.cfg.Runtime.(runtime.Rebooter)
	if !ok || n.records == nil {
		return nil, errNoRestart
	}
	return rb, n.records.err
}

// features are what this node can do.
func (n *Node) features() []string {
	if _, err := n.rebooter(); err != nil {
		return slices.DeleteFunc(slices.Clone(proto.NodeFeatures), func(f string) bool { return f == proto.NodeFeatureRestart })
	}
	return proto.NodeFeatures
}

// newService makes the new sandbox e a service, if the request says so. Its
// record is written once it runs, see started. Caller holds e.op.
func (n *Node) newService(e *entry, req proto.NodeCreateRequest) error {
	if err := checkRestartPolicy(req.RestartPolicy); err != nil {
		return err
	}
	if req.RestartPolicy != proto.RestartAlways {
		return nil
	}
	if _, err := n.rebooter(); err != nil {
		return err
	}
	if req.Run != nil {
		return errRunAndUp
	}
	e.service = &service{since: time.Now()}
	return nil
}

func checkRestartPolicy(p string) error {
	switch p {
	case "", proto.RestartNo, proto.RestartAlways:
		return nil
	}
	return conflictError(`restart_policy must be "no" or "always"`)
}

// noVM is the error for what needs the VM of e, if it has none. Caller holds
// e.op, as for the rest here.
func (e *entry) noVM() error {
	switch {
	case e.service == nil:
		return nil
	case e.state.get() == proto.StateRestarting:
		return &restartingError{e.service.reason}
	case e.service.down:
		return errDown
	}
	return nil
}

// showService makes view tell what e.service has.
func (e *entry) showService() {
	s := e.service
	if s == nil {
		e.shownRestart.Store(nil)
		return
	}
	restarts := s.restarts
	st := &proto.RestartStatus{RestartPolicy: proto.RestartAlways, Restarts: &restarts, RestartReason: s.reason}
	if at := s.at.UTC(); !s.at.IsZero() {
		st.RestartedAt = &at
	}
	e.shownRestart.Store(st)
}

// SetRestartPolicy makes a sandbox a service, or an ordinary one again.
func (n *Node) SetRestartPolicy(id, policy string) (*proto.NodeSandbox, error) {
	if err := checkRestartPolicy(policy); err != nil {
		return nil, err
	}
	always := policy == proto.RestartAlways
	if always {
		if _, err := n.rebooter(); err != nil {
			return nil, err
		}
	}
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	if st := e.state.get(); st == proto.StateError { // see stuck
		return nil, publicError("sandbox is " + st)
	}
	switch {
	case always == (e.service != nil):
	case always:
		if r := e.run.shown.Load(); r != nil && (r.State == proto.RunRunning || r.OnExit != nil) {
			return nil, errRunAndUp
		}
		e.service = &service{since: time.Now()}
		if err := n.saveService(e); err != nil {
			return nil, errors.Join(err, n.dropService(e))
		}
		// One that sleeps is woken by the reaper, unless a client paused it.
	default:
		if e.noVM() != nil {
			return nil, errDropDown
		}
		vm := e.vm()
		if err := n.dropService(e); err != nil {
			return nil, err
		}
		if rb, err := n.rebooter(); err == nil {
			if err := rb.DropDisk(vm); err != nil {
				n.log.Warn("the disk of a sandbox is kept for longer than needed", "sandbox", e.id, "err", err)
			}
		}
	}
	return n.view(e), nil
}

// saveService writes down what starting e again needs, once its disk is safe.
// An error leaves the record of before.
func (n *Node) saveService(e *entry) error {
	return n.saveServiceAs(e, e.policy, e.spec)
}

func (n *Node) saveServiceAs(e *entry, policy *proto.EgressPolicy, spec runtime.Spec) error {
	s := e.service
	rb, err := n.rebooter()
	if err == nil && !s.held && !s.down {
		switch e.state.get() {
		case proto.StateCreating, proto.StateRunning, proto.StatePaused:
			if err = rb.HoldDisk(e.vm()); err == nil {
				s.held = true
				n.records.step("disk held")
			}
		}
	}
	if err == nil {
		err = n.writeService(e, policy, spec)
	}
	if s.unsaved = err != nil; s.unsaved {
		s.retry = time.Now().Add(10 * time.Second)
	}
	e.showService()
	return err
}

func (n *Node) writeService(e *entry, policy *proto.EgressPolicy, spec runtime.Spec) error {
	ca, err := e.proxy.CAState()
	if err != nil {
		return err
	}
	spec.EgressAddr, spec.CACert = "", nil // see saveRunning
	s, v := e.service, n.view(e)
	return n.records.saveService(e.id, &serviceRecord{
		runningRecord: runningRecord{
			Version: version.Version, Spec: spec, Egress: policy, CA: ca,
			LastActive: v.LastActive, EgressIn: v.EgressBytesIn, EgressOut: v.EgressBytesOut,
			PausedBy: e.recordedPause(), Leases: e.leases.until, IdleLimits: e.idle, Auth: e.auth,
		},
		Boot: bootID(), Restarts: s.restarts, Reason: s.reason, RestartedAt: s.at, Failures: s.failures,
		Waiting: e.state.get() == proto.StateRestarting, Trying: s.trying,
	})
}

// keepService is saveService for a change that nobody waits for: the reaper
// tries again.
func (n *Node) keepService(e *entry) {
	if e.service == nil {
		return
	}
	if err := n.saveService(e); err != nil {
		n.log.Error("a sandbox that has to start again by itself has an out-of-date record", "sandbox", e.id, "err", err)
	}
}

// dropService removes the record of e, before its disk may go: from here on no
// process starts it again.
func (n *Node) dropService(e *entry) error {
	if e.service == nil {
		return nil
	}
	if err := n.records.dropService(e.id); err != nil {
		return fmt.Errorf("node: restart record: %w", err)
	}
	e.service = nil
	e.showService()
	return nil
}

// handService makes next's disk the one that e starts again from, just before
// next takes its place. After an error it is still the old one.
func (n *Node) handService(ctx context.Context, e, next *entry) error {
	if e.service == nil {
		return nil
	}
	rb, err := n.rebooter()
	if err != nil {
		return err
	}
	// Its files may be only in the memory of the guest yet.
	if err := syncGuestDisk(ctx, next); err != nil {
		return err
	}
	if err := rb.HoldDisk(next.vm()); err != nil {
		return err
	}
	n.records.step("next disk held")
	spec := e.spec.Resized(next.spec.Size())
	spec.ID, spec.Name = next.spec.ID, next.spec.Name
	spec.Template, spec.NoTemplate = next.spec.Template, next.spec.NoTemplate
	was := *e.service
	e.service.down, e.service.failures = false, 0
	if err := n.writeService(e, e.policy, spec); err != nil {
		*e.service = was
		n.keepService(e) // it may have got as far as the rename
		return fmt.Errorf("node: restart record: %w", err)
	}
	e.service.held, e.service.since = true, time.Now()
	return nil
}

// syncGuestDisk has the guest write to its disk what it has only in memory.
func syncGuestDisk(ctx context.Context, e *entry) error {
	ctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	res, err := e.guestCli.Exec(ctx, proto.ExecRequest{Cmd: []string{"sync"}, Cwd: "/", TimeoutMs: int(syncTimeout.Milliseconds())})
	if err != nil {
		return fmt.Errorf("write the files to the disk: %w", err)
	}
	if res.ExitCode != 0 {
		return publicError("the files could not be written to the disk: " + brief(cmp.Or(res.Stderr, res.Error)))
	}
	return nil
}

// serviceEnded notes that the VM of the service e is gone.
func (n *Node) serviceEnded(e *entry, reason string) {
	s := e.service
	e.guestRT.CloseIdleConnections()
	if e.state.get() == proto.StatePaused && (e.pausedBy == proto.PausedByUser || !e.suspendedAt.IsZero()) {
		s.reason, s.down = reason, true
		n.keep(e)
		return
	}
	if time.Since(s.since) >= stableAfter {
		s.failures = 0
	}
	n.serviceDown(context.Background(), e, reason)
}

// serviceDown has e started again after a pause that grows with each time.
func (n *Node) serviceDown(ctx context.Context, e *entry, reason string) {
	s := e.service
	s.failures++
	s.reason, s.down = reason, false
	s.next = time.Now().Add(restartDelay(s.failures))
	e.setPausedBy("")
	e.state.set(proto.StateRestarting)
	n.keep(e)
	n.tell(ctx, e, proto.EventSandboxRestarting, reason)
	n.log.Warn("sandbox does not run: it is started again", "sandbox", e.id, "reason", reason, "ends_in_a_row", s.failures, "after", restartDelay(s.failures))
}

// parkService pauses a service that waits to be started again.
func (e *entry) parkService() bool {
	if e.state.get() != proto.StateRestarting {
		return false
	}
	e.service.down = true
	e.state.set(proto.StatePaused)
	e.pausedAt = time.Now()
	return true
}

// startRestart starts e again beside the rest of the reaper's work, if its time
// has come and there is a place for it.
func (n *Node) startRestart(ctx context.Context, wg *sync.WaitGroup, e *entry) {
	if !e.op.TryLock() {
		return
	}
	if e.state.get() != proto.StateRestarting || e.service == nil || time.Now().Before(e.service.next) || n.isClosing() {
		e.op.Unlock()
		return
	}
	places := n.restarting
	if e.service.failures > 0 {
		places = n.retrying
	}
	select {
	case places <- struct{}{}:
	default:
		e.op.Unlock()
		return // a later tick
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() { <-places }()
		defer e.op.Unlock()
		_ = n.startAgain(ctx, e) // it told, and says when it tries again
	}()
}

// startAgain boots a service that has no VM on its disk. A failure is noted, and
// the next try comes later; not when ctx ended, which is no fault of the sandbox.
func (n *Node) startAgain(ctx context.Context, e *entry) error {
	s := e.service
	s.restarts++
	s.at = time.Now()
	why := s.reason
	sctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	e.stopStart.Store(&stop)
	defer e.stopStart.Store(nil)
	s.trying = true
	n.keepService(e) // before: also a try that takes the node down counts
	tctx, cancel := context.WithTimeout(sctx, restartTimeout)
	defer cancel()
	err := n.bootAgain(tctx, e)
	s.trying = false
	if err != nil {
		if sctx.Err() != nil {
			s.restarts--
			n.keepService(e)
			return context.Cause(sctx)
		}
		n.log.Error("sandbox did not start again", "sandbox", e.id, "err", err)
		n.serviceDown(ctx, e, "it did not start again: "+publicReason(err))
		return &restartingError{s.reason}
	}
	s.down, s.since = false, time.Now()
	e.setPausedBy("")
	e.state.set(proto.StateRunning)
	e.touch()
	n.keep(e)
	n.tell(ctx, e, proto.EventSandboxRestarted, why)
	n.log.Info("sandbox started again on its disk", "sandbox", e.id, "reason", why, "restarts", s.restarts)
	return nil
}

// stopRestart ends a boot that is under way, for who can't wait for it: a pause
// or a delete. The sandbox is then as it was before.
func (e *entry) stopRestart() {
	if stop := e.stopStart.Load(); stop != nil {
		(*stop)(errStartStopped)
	}
}

func (n *Node) stopRestartOf(id string) {
	if e, ok := n.get(id); ok {
		e.stopRestart()
	}
}

// syncForPause has a service write to its disk before a pause: the machine may
// restart before it runs again, and then the disk is all there is.
func (n *Node) syncForPause(ctx context.Context, e *entry) {
	if e.service == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, lastSyncTimeout)
	defer cancel()
	if err := syncGuestDisk(ctx, e); err != nil {
		n.log.Warn("the last writes of a sandbox may be lost if its server restarts", "sandbox", e.id, "err", err)
	}
}

// syncServices is that for all services when the node stops, also for those
// whose VM goes on: the machine may be about to restart.
func (n *Node) syncServices() {
	ctx, cancel := context.WithTimeout(context.Background(), lastSyncTimeout)
	defer cancel()
	n.mu.Lock()
	es := slices.Collect(maps.Values(n.sbx))
	n.mu.Unlock()
	var wg sync.WaitGroup
	for _, e := range es {
		// Without its lock, as any call: an operation on it may take longer.
		if e.shownRestart.Load() == nil || e.state.get() != proto.StateRunning {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := syncGuestDisk(ctx, e); err != nil {
				n.log.Warn("the last writes of a sandbox may be lost if its server restarts", "sandbox", e.id, "err", err)
			}
		}()
	}
	wg.Wait()
}

func (n *Node) bootAgain(ctx context.Context, e *entry) (err error) {
	rb, err := n.rebooter()
	if err != nil {
		return err
	}
	if err := n.unkeep(e); err != nil { // that VM is gone
		return err
	}
	n.stopProxy(e)
	if err := rb.Halt(ctx, e.vm()); err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		n.stopProxy(e)
		e.guestRT.CloseIdleConnections()
		cctx, cancel := detach(ctx)
		defer cancel()
		if herr := rb.Halt(cctx, e.vm()); herr != nil {
			err = errors.Join(err, herr)
		}
	}()
	if err := n.startProxy(e); err != nil {
		return err
	}
	// The size that waited for a start from the disk. A smaller disk takes a copy
	// of it, and goes on waiting.
	want := nextSize(e)
	size := want
	size.DiskMiB = max(want.DiskMiB, e.spec.Size().DiskMiB)
	now := e.spec.Resized(size)
	now.EgressAddr = e.egressAddr
	if want != size {
		now.Next = &want
	}
	spec := now
	// As in stage: the services of the template wait for the environment.
	spec.Name, spec.Env, spec.HoldStart, spec.Durable = e.id, nil, true, true
	if _, err := rb.Reboot(ctx, spec); err != nil {
		return err
	}
	n.records.step("booted again")
	e.guestRT.CloseIdleConnections() // they led to the VM before
	if err := n.introduceWith(ctx, e, e); err != nil {
		return err
	}
	e.setSpec(now)
	n.measureDisk(e)
	n.guestTold(e, nil)
	return nil
}

// tendService is the reaper's part for a service that is not down.
func (n *Node) tendService(ctx context.Context, e *entry, now time.Time) {
	s := e.service
	if s.failures > 0 && e.state.get() == proto.StateRunning && now.Sub(s.since) >= stableAfter {
		s.failures = 0 // also in the record: a restart of the machine finds it healthy
		n.keepService(e)
	}
	if s.unsaved && !now.Before(s.retry) {
		n.keepService(e)
	}
	if e.state.get() == proto.StateRunning || e.pausedBy == proto.PausedByUser || !e.suspendedAt.IsZero() || now.Before(s.next) {
		return
	}
	// The node had put it to sleep before it was one, or its owner is back.
	if err := n.ensureRunning(ctx, e); err != nil && e.state.get() != proto.StateRestarting {
		s.failures++
		s.next = time.Now().Add(restartDelay(s.failures))
		n.log.Error("a sandbox that has to run does not wake", "sandbox", e.id, "err", err)
	}
}

// leaveService ends the VM of a service that can't outlive this process, for the
// next one to boot it again. syncServices was before. Nothing here may delete the
// disk.
func (n *Node) leaveService(e *entry) error {
	if e.state.get() == proto.StateRunning {
		if err := n.pullAuth(context.Background(), e, false); err != nil {
			n.log.Warn("agent session not read before the end of a sandbox", "sandbox", e.id, "err", err)
		}
	}
	err := n.saveService(e)
	n.stopProxy(e)
	e.guestRT.CloseIdleConnections()
	if rb, ok := n.cfg.Runtime.(runtime.Rebooter); ok && e.service.held {
		err = errors.Join(err, rb.Halt(context.Background(), e.vm()))
	}
	return errors.Join(err, n.unkeep(e))
}

// loadServices takes back the services of the node before this one: those that
// loadRunning did not adopt are started again once the node runs. A record that
// can't be read costs only its own sandbox, and stays for the operator, with the
// disk.
func (n *Node) loadServices() {
	if n.records == nil || n.records.err != nil {
		return
	}
	rb, _ := n.cfg.Runtime.(runtime.Rebooter)
	ids, err := n.records.listServices()
	if err != nil {
		n.log.Error("can't tell which sandboxes have to start again: none is, and their disks are kept", "dir", n.records.servicesDir(), "err", err)
		return
	}
	disks := map[string]bool{}
	key, keyErr := n.records.key(false)
	boot := bootID()
	for _, id := range ids {
		var r *serviceRecord
		err := keyErr
		if err == nil {
			r, err = n.records.readService(key, id)
		}
		if e, here := n.get(id); here {
			// Its VM or its snapshot has all the rest. That there is a record says
			// that it is a service, whatever is in it.
			e.service = &service{since: time.Now(), held: e.state.get() != proto.StateHibernated && rb != nil && rb.HasDisk(e.vm())}
			if err == nil {
				e.service.restarts, e.service.reason, e.service.at, e.service.failures = r.Restarts, r.Reason, r.RestartedAt, r.Failures
			}
			n.keepService(e)
			disks[e.vm()] = true
			continue
		}
		if err != nil {
			n.log.Error("sandbox lost: its restart record can't be read; the record and the disk are left in place", "sandbox", id, "record", n.records.servicePath(id), "err", err)
			disks[id], disks[otherVM(id, id)] = true, true
			continue
		}
		if rb != nil && !rb.HasDisk(r.Spec.ID) {
			n.log.Error("sandbox lost: it had to start again, but its disk is gone", "sandbox", id)
			if err := n.records.dropService(id); err != nil {
				n.log.Warn("could not remove a record", "sandbox", id, "err", err)
			}
			continue
		}
		disks[r.Spec.ID] = true
		if err := n.loadService(id, r, boot); err != nil {
			n.log.Error("sandbox lost: its restart record can't be used; the record and the disk are left in place", "sandbox", id, "err", err)
		}
	}
	if rb != nil {
		if err := rb.SweepDisks(disks); err != nil {
			n.log.Warn("could not remove the disks of sandboxes that are gone", "err", err)
		}
	}
}

// loadService makes the record of a service without a VM a sandbox of this node.
func (n *Node) loadService(id string, r *serviceRecord, boot string) error {
	e, err := n.entryOf(id, &r.runningRecord)
	if err != nil {
		return err
	}
	e.authOut = len(e.auth) > 0
	e.takePause(r.PausedBy)
	s := &service{restarts: r.Restarts, reason: r.Reason, at: r.RestartedAt, failures: r.Failures, held: true}
	if r.Trying { // the node or the machine went down with that boot
		s.failures++
	}
	s.next = time.Now().Add(restartDelay(s.failures))
	e.service = s
	paused := e.pausedBy == proto.PausedByUser || !e.suspendedAt.IsZero()
	if !r.Waiting && !(paused && r.Boot == boot && r.Reason != "") {
		s.reason = "its node started again and its machine was gone"
		if r.Boot != boot {
			s.reason = "its server started again"
		}
	}
	if paused {
		s.down = true
		e.pausedAt = time.Now()
		e.state.set(proto.StatePaused)
	} else {
		e.setPausedBy("")
		e.state.set(proto.StateRestarting)
		if !r.Waiting {
			n.tell(context.Background(), e, proto.EventSandboxRestarting, s.reason)
		}
	}
	e.showService()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sbx[id] = e
	return nil
}

// entryOf is the entry of a sandbox from its record, with the policy and the CA
// of that from before its proxy listens.
func (n *Node) entryOf(id string, r *runningRecord) (*entry, error) {
	proxy := egress.New(id, r.Egress)
	if len(r.CA) > 0 {
		var err error
		if proxy, err = egress.NewWithCA(id, r.Egress, r.CA); err != nil {
			return nil, err
		}
	}
	e := n.newEntryWith(id, r.Egress, proxy)
	e.setSpec(r.Spec)
	e.vmID.Store(r.Spec.ID)
	e.idle = r.IdleLimits
	e.leases.restore(r.Leases)
	e.auth = r.Auth
	e.egressIn, e.egressOut = r.EgressIn, r.EgressOut
	e.lastActive.Store(r.LastActive.UnixNano())
	return e, nil
}

// notAdopted says in the log what becomes of a sandbox whose VM is not taken
// back.
func (n *Node) notAdopted(id, msg string, err error) {
	if n.records.isService(id) {
		n.log.Warn("sandbox has to start again: "+msg, "sandbox", id, "err", err)
		return
	}
	n.log.Error("sandbox lost: "+msg, "sandbox", id, "err", err)
}

func (n *Node) handleRestartPolicy(w http.ResponseWriter, r *http.Request) {
	var req proto.NodeRestartPolicy
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s, err := n.SetRestartPolicy(r.PathValue("id"), req.RestartPolicy)
	n.reply(w, r, s, err)
}
