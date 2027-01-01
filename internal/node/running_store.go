package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/version"
)

// A running or paused sandbox whose VM can outlive the node's process (a
// runtime.Keeper: Firecracker with its jailer) has a record of what the next
// process needs to take it back: what the node knows of it, its proxy's CA
// with its key, and which process its VMM is. It is encrypted like the
// hibernation records, with the same key, and written the same safe way:
//
//	<StateDir>/running/<id>.rec
//
// A record is written once the sandbox runs and whenever what it says changes,
// and removed before the VM can be destroyed or replaced. So a node killed in
// the middle of a create, fork, rebuild or destroy leaves a VM without a
// record, which the next one removes, or a record of a VM that is still the
// same. A hibernation record wins over it: the VM had only its destroy left.

const (
	runningDirName = "running"
	runningHeader  = "Safepit running sandbox v1\n"

	// adoptTimeout bounds what one VMM may take to answer a starting node, and
	// adoptParallel how many are asked at once. It is nearly all waiting. So VMMs
	// that don't answer hold up the start by adoptTimeout for every
	// adoptParallel of them, and cost no other sandbox its time.
	adoptTimeout  = 10 * time.Second
	adoptParallel = 64
)

// runningRecord is what adopting a sandbox needs besides its VM. A new field that
// limits what the sandbox may do belongs in requiredFields.
type runningRecord struct {
	Requires   []string            `json:"requires,omitempty"` // set by marshalRecord
	Version    string              `json:"safepit_version"`
	Spec       runtime.Spec        `json:"spec"`
	Egress     *proto.EgressPolicy `json:"egress"`
	CA         []byte              `json:"egress_ca,omitempty"`
	LastActive time.Time           `json:"last_active"`
	EgressIn   int64               `json:"egress_bytes_in"`
	EgressOut  int64               `json:"egress_bytes_out"`
	// PausedBy counts only if the VM is found paused.
	PausedBy string               `json:"paused_by,omitempty"`
	Leases   map[string]time.Time `json:"leases,omitempty"`
	proto.IdleLimits
	Auth map[string]proto.AuthBundle `json:"auth,omitempty"`
	VM   *runtime.Kept               `json:"vm"`
}

func (s *hibernateStore) runningDir() string {
	return filepath.Join(filepath.Dir(s.dir), runningDirName)
}

func (s *hibernateStore) runningPath(id string) string {
	return filepath.Join(s.runningDir(), id+recordSuffix)
}

// listRunning lists the records, and removes half-written ones.
func (s *hibernateStore) listRunning() ([]string, error) {
	entries, err := os.ReadDir(s.runningDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, recordTmp) {
			_ = os.Remove(filepath.Join(s.runningDir(), name))
		} else if id, ok := strings.CutSuffix(name, recordSuffix); ok && validRecordID(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (s *hibernateStore) saveRunning(id string, r *runningRecord) error {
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
	plain, err := marshalRecord(r, &r.Requires)
	if err != nil {
		return err
	}
	b, err := sealWith(key, runningHeader, id, plain)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.runningDir(), 0o700); err != nil {
		return err
	}
	s.step("running record not written")
	return s.write(s.runningPath(id), b)
}

// dropRunning removes a record: from here on no process adopts the VM.
func (s *hibernateStore) dropRunning(id string) error {
	err := os.Remove(s.runningPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return syncDir(s.runningDir())
}

// readRunning returns a recordError for a record that is there but can't be used.
func (s *hibernateStore) readRunning(key []byte, id string) (*runningRecord, error) {
	b, err := os.ReadFile(s.runningPath(id))
	if err != nil {
		return nil, err
	}
	plain, err := unsealWith(key, runningHeader, id, b)
	if err != nil {
		return nil, &recordError{reason: err.Error()}
	}
	var r runningRecord
	// A field of another type leaves the others readable, for the message. The
	// error is not shown: it may have some of the record.
	read := &r
	if json.Unmarshal(plain, &r) != nil {
		read = nil // what it says of the VM may be half of it
	}
	by := "its record"
	if r.Version != "" {
		by += " was written by Safepit " + r.Version + " and"
	}
	if missing := unknownFields(r.Requires); missing != "" {
		return nil, &recordError{by + " " + missing, read}
	}
	if read == nil || r.VM == nil || !isVMOf(r.Spec.ID, id) {
		return nil, &recordError{by + " makes no sense to this version (" + version.Version + ")", read}
	}
	return read, nil
}

// ---- The node's side ----

// keep records e for the next process, when its runtime can leave the VM
// running. When it can't be written, no older record may stay. A VM whose memory
// is still on its way is recorded once that is there. Caller holds e.op.
func (n *Node) keep(e *entry) {
	if n.records == nil {
		return
	}
	if _, ok := n.cfg.Runtime.(runtime.Keeper); !ok || n.moved() {
		return
	}
	if ml, ok := n.cfg.Runtime.(runtime.MemoryLoader); ok && ml.MemoryPending(e.vm()) {
		vm := e.vm()
		go func() {
			// It ends with the sandbox at the latest.
			if ml.WaitMemory(context.Background(), vm) != nil {
				return
			}
			e.op.Lock()
			defer e.op.Unlock()
			// A node that closes does this itself, before it lets the VM go.
			if !n.isClosing() && e.vm() == vm {
				n.keep(e)
			}
		}()
	}
	switch e.state.get() {
	case proto.StateRunning, proto.StatePaused:
	default:
		return
	}
	if err := n.saveRunning(e, e.policy, e.spec); err != nil {
		n.log.Warn("the sandbox will not outlive a restart of its node", "sandbox", e.id, "err", err)
		if err := n.unkeep(e); err != nil {
			n.log.Error("a sandbox has an out-of-date record", "sandbox", e.id, "err", err)
		}
	}
}

// saveRunning writes e's record, with policy and spec. Caller holds e.op.
func (n *Node) saveRunning(e *entry, policy *proto.EgressPolicy, spec runtime.Spec) error {
	k, ok := n.cfg.Runtime.(runtime.Keeper)
	if !ok || n.records == nil {
		return runtime.ErrNotKept
	}
	vm, err := k.Keep(e.vm())
	if errors.Is(err, runtime.ErrNotKept) {
		if !e.kept {
			return nil
		}
		return n.unkeep(e) // nothing to keep, and nothing kept
	}
	if err != nil {
		return err
	}
	ca, err := e.proxy.CAState()
	if err != nil {
		return err
	}
	spec.EgressAddr, spec.CACert = "", nil // of this process; the CA is above
	v := n.view(e)
	err = n.records.saveRunning(e.id, &runningRecord{
		Version: version.Version, Spec: spec, Egress: policy, CA: ca,
		LastActive: v.LastActive, EgressIn: v.EgressBytesIn, EgressOut: v.EgressBytesOut,
		PausedBy: e.recordedPause(), Leases: e.leases.until,
		IdleLimits: e.idle, Auth: e.auth, VM: vm,
	})
	if err == nil {
		e.kept = true
	}
	return err
}

// unkeep removes e's record, before its VM goes or changes. Caller holds e.op.
func (n *Node) unkeep(e *entry) error {
	if n.records == nil || n.records.err != nil {
		return nil
	}
	if err := n.records.dropRunning(e.id); err != nil {
		return fmt.Errorf("node: running record: %w", err)
	}
	e.kept = false
	return nil
}

// leaveMemoryTimeout is how long a node that stops waits for the memory of a
// sandbox that just woke. systemd gives it 45 s for everything.
const leaveMemoryTimeout = 20 * time.Second

// awaitMemory waits until e, if it just woke, has all of its memory: nobody
// brings the rest once this process is gone. Caller holds e.op.
func (n *Node) awaitMemory(e *entry) {
	ml, ok := n.cfg.Runtime.(runtime.MemoryLoader)
	if !ok || e.kept || !ml.MemoryPending(e.vm()) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), leaveMemoryTimeout)
	defer cancel()
	if err := ml.WaitMemory(ctx, e.vm()); err != nil {
		n.log.ErrorContext(ctx, "a sandbox that just woke can't be left running: it is destroyed", "sandbox", e.id, "err", err)
	}
}

// leaveRunning ends this process's part in a sandbox whose VM the next one
// adopts, and reports whether e is one. Caller holds e.op.
func (n *Node) leaveRunning(e *entry) bool {
	k, ok := n.cfg.Runtime.(runtime.Keeper)
	if !ok {
		return false
	}
	if ml, ok := n.cfg.Runtime.(runtime.MemoryLoader); !e.kept && !(ok && ml.MemoryPending(e.vm())) {
		// Its memory may have come since the node began to stop: from then on
		// keep leaves it to this.
		n.keep(e)
	}
	if !e.kept {
		return false
	}
	// Its counters and last activity as they are now.
	if err := n.saveRunning(e, e.policy, e.spec); err != nil || !e.kept {
		n.log.Error("the sandbox can't be left running for the next start: it is destroyed", "sandbox", e.id, "err", err)
		return false
	}
	n.stopProxy(e)
	e.guestRT.CloseIdleConnections()
	k.Release(e.vm())
	return true
}

// loadRunning adopts the VMs that the process before this one left running,
// and has the runtime remove what is left. One that can't be adopted costs
// only its own sandbox, which the gateway then marks lost, or which stays as it
// is when only its record is the problem (see spare).
func (n *Node) loadRunning() {
	k, ok := n.cfg.Runtime.(runtime.Keeper)
	if !ok {
		if n.records != nil && n.records.err == nil {
			ids, _ := n.records.listRunning()
			for _, id := range ids {
				n.log.Error("sandbox lost: this node's runtime can't take back a running VM", "sandbox", id, "runtime", n.cfg.Runtime.Name())
				_ = n.records.dropRunning(id)
			}
		}
		return
	}
	if n.records != nil && n.records.err != nil {
		// Logged by loadHibernated. The VMs stay for a start that can read
		// their records.
		return
	}
	n.adoptRunning(k)
	if n.records != nil && n.records.err != nil {
		return
	}
	n.ownLater(func() {
		if err := k.SweepLeftovers(); err != nil {
			n.log.Error("could not remove what a previous node left running", "err", err)
		}
	})
}

func (n *Node) adoptRunning(k runtime.Keeper) {
	if n.records == nil {
		return
	}
	s := n.records
	ids, err := s.listRunning()
	if err != nil {
		s.err = fmt.Errorf("running sandboxes: %w", err)
		n.log.Error("can't tell which sandboxes the previous node left running: their VMs stay, and none is adopted or hibernated until this is fixed and the node restarted", "dir", s.runningDir(), "err", err)
		return
	}
	if len(ids) == 0 {
		return
	}
	key, keyErr := s.key(false)
	var adopted atomic.Int64
	adopt := func(id string) {
		drop := func() {
			if err := s.dropRunning(id); err != nil {
				n.log.Warn("could not remove a record", "sandbox", id, "err", err)
			}
		}
		lost := func(msg string, err error) {
			if n.fails(id, err) {
				return
			}
			n.log.Error("sandbox lost: "+msg, "sandbox", id, "err", err)
			n.ownLater(drop)
		}
		// unusable is lost, unless the VM runs: then only its record is wrong.
		unusable := func(why *recordError, err error) {
			if n.fails(id, err) {
				return
			}
			if !n.spare(k, id, why) {
				lost("its record can't be used, and its VM is gone", err)
				return
			}
			n.log.Error("a sandbox that runs can't be taken back: its VM stays, without a network, until a version that can read its record starts or it is deleted",
				"sandbox", id, "record", s.runningPath(id), "err", err)
		}
		n.mu.Lock()
		_, hibernated := n.sbx[id]
		n.mu.Unlock()
		if hibernated {
			// Hibernated but for the destroy of its VM.
			n.ownLater(drop)
			return
		}
		if keyErr != nil {
			unusable(&recordError{reason: "its record can't be decrypted: the key of the node is missing or damaged"}, keyErr)
			return
		}
		r, err := s.readRunning(key, id)
		var why *recordError
		if err != nil {
			if !errors.As(err, &why) {
				why = &recordError{reason: "its record can't be read"} // err has a path
			}
			unusable(why, err)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), adoptTimeout)
		defer cancel()
		if err := n.adoptOne(ctx, k, id, r); errors.As(err, &why) {
			unusable(why, err)
			return
		} else if err != nil {
			lost("its VM can't be taken back", err)
			return
		}
		adopted.Add(1)
	}
	// All of them end before this returns: what is not adopted by then is
	// destroyed as a leftover.
	var wg sync.WaitGroup
	places := make(chan struct{}, adoptParallel)
	for _, id := range ids {
		places <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-places; wg.Done() }()
			adopt(id)
		}()
	}
	wg.Wait()
	if c := adopted.Load(); c > 0 {
		n.log.Info("sandboxes left running by the previous run are back", "count", c)
	}
}

// adoptOne makes the VM of a record a sandbox of this node, with the policy
// and the CA of the record from before its proxy listens. It takes a place
// even over the capacity: it was there first.
func (n *Node) adoptOne(ctx context.Context, k runtime.Keeper, id string, r *runningRecord) error {
	proxy := egress.New(id, r.Egress)
	if len(r.CA) > 0 {
		var err error
		if proxy, err = egress.NewWithCA(id, r.Egress, r.CA); err != nil {
			return &recordError{"its record was written by Safepit " + r.Version + " and the CA of its egress proxy can't be read", r}
		}
	}
	e := n.newEntryWith(id, r.Egress, proxy)
	e.setSpec(r.Spec)
	e.vmID.Store(r.Spec.ID)
	e.idle = r.IdleLimits
	e.leases.restore(r.Leases)
	e.auth = r.Auth // and the guest still has them
	e.egressIn, e.egressOut = r.EgressIn, r.EgressOut
	e.lastActive.Store(r.LastActive.UnixNano())
	if n.cfg.From != nil && r.VM != nil {
		r.VM.Output = n.cfg.From.Outputs[id]
	}
	paused, err := k.Adopt(ctx, r.Spec, r.VM)
	if err != nil {
		return err
	}
	if n.cfg.From != nil {
		ln := n.cfg.From.Listeners[id]
		if ln == nil {
			return errors.New("the process before this one did not hand it over")
		}
		n.serveProxy(e, ln)
	} else if err := n.startProxy(e); err != nil {
		dctx, cancel := detach(ctx)
		defer cancel()
		if derr := n.cfg.Runtime.Destroy(dctx, e.vm()); derr != nil {
			err = errors.Join(err, derr)
		}
		return fmt.Errorf("egress proxy: %w", err)
	}
	e.spec.EgressAddr = e.egressAddr
	e.kept = true
	// The process before may have written a record that it did not get to tell about.
	e.nap.loose, e.nap.tell = n.hadKeys(), n.hadKeys()
	e.state.set(proto.StateRunning)
	if paused {
		e.state.set(proto.StatePaused)
		e.pausedAt = time.Now()
		e.takePause(r.PausedBy)
		e.authOut = len(e.auth) > 0 // the pause took them out, or they are found there
	}
	if n.cfg.From != nil {
		n.takeOver(e, n.cfg.From.State.Sandboxes[id])
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sbx[id] = e
	return nil
}

// StopSandboxes stops the sandboxes that a node on dataDir left running, and
// forgets them; their gateway marks them lost. The node must be stopped.
func StopSandboxes(dataDir string) (stopped int, err error) {
	s := newHibernateStore(dataDir)
	_, vmsErr := os.Stat(filepath.Join(dataDir, "vms"))
	_, recErr := os.Stat(s.runningDir())
	if errors.Is(vmsErr, fs.ErrNotExist) && errors.Is(recErr, fs.ErrNotExist) {
		return 0, nil // no node ran microVMs here
	}
	if _, _, err := s.open(); err != nil {
		return 0, fmt.Errorf("stop the node first: %w", err)
	}
	defer s.close()
	ids, err := s.listRunning()
	if err != nil {
		return 0, err
	}
	n, err := runtime.StopLeftovers(dataDir)
	if err != nil {
		return n, err
	}
	for _, id := range ids {
		if err := s.dropRunning(id); err != nil {
			return n, err
		}
	}
	return n, nil
}
