package node

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// A hibernated sandbox outlives its node's process: its memory and disk are in
// the SnapshotStore, and what the node knows about it (env, limits, egress
// policy with its credentials) is in a record under Config.StateDir, encrypted
// with a key of its own:
//
//	<StateDir>/hibernate-key          32 random bytes in hex
//	<StateDir>/hibernated/<id>.rec    the snapshot in the store may be resumed
//	<StateDir>/hibernated/<id>.stale  whatever the store has may not: it is
//	                                  half-written, or the sandbox ran since
//
// <id>.stale exists from before a snapshot is started until the sandbox is
// destroyed, except while <id>.rec takes its place. A node that finds one at
// start deletes that snapshot. When both exist, a crash came between writing
// the record and removing the mark, and the record holds.

const (
	recordsDirName = "hibernated"
	recordsKeyName = "hibernate-key"
	recordSuffix   = ".rec"
	staleSuffix    = ".stale"
	recordTmp      = ".tmp-"

	// recordHeader starts every record. It names the format, and is part of
	// what the encryption authenticates.
	recordHeader = "Safepit hibernated sandbox v1\n"

	// loadTimeout bounds what a starting node asks of the SnapshotStore about
	// its records. What it could not ask in that time it takes on trust. Deleting
	// what nobody may resume then has as long again.
	loadTimeout = 10 * time.Second
	// loadParallel is how many snapshots it asks about at once.
	loadParallel = 64
)

// hibernateRecord is what resuming a sandbox needs besides its snapshot. The
// policy is the whole API type, so that a field added to it is kept too, and
// one that an older record does not have gets its default. A new field that
// limits what the sandbox may do belongs in requiredFields.
type hibernateRecord struct {
	Requires   []string            `json:"requires,omitempty"` // set by marshalRecord
	Spec       runtime.Spec        `json:"spec"`
	Egress     *proto.EgressPolicy `json:"egress"`
	Manifest   *snapshot.Manifest  `json:"manifest"`
	LastActive time.Time           `json:"last_active"`
	EgressIn   int64               `json:"egress_bytes_in"`
	EgressOut  int64               `json:"egress_bytes_out"`
	PausedBy   string              `json:"paused_by,omitempty"`
	proto.IdleLimits
	Auth map[string]proto.AuthBundle `json:"auth,omitempty"`
	// Only of one that sleeps because it moves, see entry.carried.
	CA     []byte               `json:"egress_ca,omitempty"`
	Leases map[string]time.Time `json:"leases,omitempty"`
	// Sleep is the record of it in the bucket, and SleepAt its number
	// (hibernate_shared.go).
	Sleep   string `json:"sleep,omitempty"`
	SleepAt int64  `json:"sleep_at,omitempty"`
}

// hibernateStore keeps the records. Its methods are called with the sandbox's
// entry.op held, or by New.
type hibernateStore struct {
	dir     string
	keyPath string
	lock    *os.File
	// err is why the records could not be read at all: the node then can't
	// say which sandboxes it has, and writes no records either.
	err error
	// given is the lock from the process before this one, and quick leaves
	// writing to the disk itself to the system (handover.go).
	given *os.File
	quick atomic.Bool

	// atStep, set by tests, is called between two changes on disk.
	atStep func(step string)
}

func newHibernateStore(stateDir string) *hibernateStore {
	return &hibernateStore{
		dir:     filepath.Join(stateDir, recordsDirName),
		keyPath: filepath.Join(stateDir, recordsKeyName),
	}
}

// open takes the directory for this process and lists what is in it.
func (s *hibernateStore) open() (records, stale []string, err error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, nil, err
	}
	// Two nodes on one directory would each take the other's snapshots for
	// leftovers. The runtimes have such a lock too, the local one excepted.
	f, err := s.takeLock()
	if err != nil {
		return nil, nil, err
	}
	s.lock = f
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, recordTmp) {
			_ = os.Remove(filepath.Join(s.dir, name))
		} else if id, ok := strings.CutSuffix(name, recordSuffix); ok && validRecordID(id) {
			records = append(records, id)
		} else if id, ok := strings.CutSuffix(name, staleSuffix); ok && validRecordID(id) {
			stale = append(stale, id)
		}
	}
	return records, stale, nil
}

func (s *hibernateStore) takeLock() (*os.File, error) {
	path := filepath.Join(s.dir, ".lock")
	if s.given != nil {
		have, err := s.given.Stat()
		if err != nil {
			return nil, err
		}
		if want, err := os.Stat(path); err != nil || !os.SameFile(have, want) {
			return nil, fmt.Errorf("the lock that was handed over is not that of %s", s.dir)
		}
		return s.given, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s is used by another sp node on this machine: give each its own --data-dir", s.dir)
		}
		return nil, fmt.Errorf("lock %s: %w", s.dir, err)
	}
	return f, nil
}

// copyOf is another descriptor of a file, for another process.
func copyOf(f *os.File) (*os.File, error) {
	if f == nil {
		return nil, errors.New("node: it has no lock on its records")
	}
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		return nil, os.NewSyscallError("dup", err)
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), f.Name()), nil
}

// close lets another node use the directory.
func (s *hibernateStore) close() {
	if s.lock != nil {
		s.lock.Close()
	}
}

// validRecordID keeps an id from being anything but a file name.
func validRecordID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func (s *hibernateStore) path(id, suffix string) string {
	return filepath.Join(s.dir, id+suffix)
}

func (s *hibernateStore) step(name string) {
	if s.atStep != nil {
		s.atStep(name)
	}
}

// key reads the key. create makes one when there is none; a file that is
// there but isn't a key is never replaced.
func (s *hibernateStore) key(create bool) ([]byte, error) {
	b, err := os.ReadFile(s.keyPath)
	if errors.Is(err, fs.ErrNotExist) && create {
		k := make([]byte, 32)
		if _, err := rand.Read(k); err != nil {
			return nil, err
		}
		// Another record being saved may have made one meanwhile: that one.
		if err := writeDurable(s.keyPath, []byte(hex.EncodeToString(k)+"\n"), os.Link); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		b, err = os.ReadFile(s.keyPath)
	}
	if err != nil {
		return nil, err
	}
	k, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(k) != 32 {
		return nil, errBadKey
	}
	return k, nil
}

var errBadKey = errors.New("the key file does not hold a key")

func recordCipher(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// seal is header || nonce || ciphertext || tag; the header and the id are
// authenticated, so a record can't pass for another sandbox's.
func seal(key []byte, id string, plain []byte) ([]byte, error) {
	return sealWith(key, recordHeader, id, plain)
}

// sealWith is seal for records of another kind, which header names.
func sealWith(key []byte, recordHeader, id string, plain []byte) ([]byte, error) {
	gcm, err := recordCipher(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte(recordHeader), nonce...)
	return gcm.Seal(out, nonce, plain, []byte(recordHeader+id)), nil
}

// unseal's errors never hold the content or the key.
func unseal(key []byte, id string, b []byte) ([]byte, error) {
	return unsealWith(key, recordHeader, id, b)
}

func unsealWith(key []byte, recordHeader, id string, b []byte) ([]byte, error) {
	gcm, err := recordCipher(key)
	if err != nil {
		return nil, err
	}
	b, ok := bytes.CutPrefix(b, []byte(recordHeader))
	if !ok {
		return nil, errors.New("not a record, or one of another version of Safepit")
	}
	if len(b) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("the record is cut short")
	}
	plain, err := gcm.Open(nil, b[:gcm.NonceSize()], b[gcm.NonceSize():], []byte(recordHeader+id))
	if err != nil {
		return nil, errors.New("the record is damaged, or was written with another key")
	}
	return plain, nil
}

func (s *hibernateStore) read(key []byte, id string) (*hibernateRecord, error) {
	b, err := os.ReadFile(s.path(id, recordSuffix))
	if err != nil {
		return nil, err
	}
	plain, err := unseal(key, id, b)
	if err != nil {
		return nil, err
	}
	return parseRecord(id, plain)
}

func parseRecord(id string, plain []byte) (*hibernateRecord, error) {
	var r hibernateRecord
	err := json.Unmarshal(plain, &r)
	if missing := unknownFields(r.Requires); missing != "" {
		return nil, errors.New("the record " + missing)
	}
	if err != nil || r.Manifest == nil || !isVMOf(r.Spec.ID, id) {
		return nil, errors.New("the record makes no sense")
	}
	return &r, nil
}

// begin marks the sandbox's snapshot as not to be resumed, before one is
// written.
func (s *hibernateStore) begin(id string) error {
	if s.err != nil {
		return s.err
	}
	if !validRecordID(id) {
		return fmt.Errorf("sandbox id %q can't name a file", id)
	}
	if err := s.invalidate(id); err != nil {
		return err
	}
	if _, err := os.Stat(s.path(id, staleSuffix)); err == nil {
		return nil
	}
	return writeDurable(s.path(id, staleSuffix), nil, os.Rename)
}

// save writes the record, in place of the one before. Once it returns nil the
// sandbox can be resumed by another process.
func (s *hibernateStore) save(id string, r *hibernateRecord) error {
	if s.err != nil {
		return s.err
	}
	key, err := s.key(true)
	if err != nil {
		return fmt.Errorf("%s: %w", s.keyPath, err)
	}
	plain, err := marshalRecord(r, &r.Requires)
	if err != nil {
		return err
	}
	b, err := seal(key, id, plain)
	if err != nil {
		return err
	}
	s.step("record not written")
	if err := writeDurable(s.path(id, recordSuffix), b, func(tmp, dst string) error {
		s.step("record in a temporary file")
		return os.Rename(tmp, dst)
	}); err != nil {
		return err
	}
	s.step("record written, mark still there")
	// Only tidiness: the record holds whether or not the mark is there.
	_ = os.Remove(s.path(id, staleSuffix))
	return nil
}

// invalidate turns the record, if there is one, into a mark: from here on no
// process resumes the sandbox from its snapshot.
func (s *hibernateStore) invalidate(id string) error {
	err := s.move(id, recordSuffix, staleSuffix)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// revalidate undoes an invalidate that found a record, for a sandbox that did
// not run after all.
func (s *hibernateStore) revalidate(id string) error {
	return s.move(id, staleSuffix, recordSuffix)
}

func (s *hibernateStore) move(id, from, to string) error {
	if err := os.Rename(s.path(id, from), s.path(id, to)); err != nil {
		return err
	}
	return syncDir(s.dir)
}

// forget removes the mark of a sandbox that has nothing in the store any more.
func (s *hibernateStore) forget(id string) error {
	if err := os.Remove(s.path(id, staleSuffix)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// writeDurable writes a 0600 file that is complete, whatever happens, once
// place (os.Rename, or os.Link to keep a file already there) put it at path.
func writeDurable(path string, b []byte, place func(tmp, dst string) error) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, recordTmp+"*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = place(tmp.Name(), path)
	}
	if err != nil {
		return err
	}
	return syncDir(dir)
}

// write is writeDurable in place of what is at path, or with quick only as good
// as a rename.
func (s *hibernateStore) write(path string, b []byte) error {
	if !s.quick.Load() {
		return writeDurable(path, b, os.Rename)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), recordTmp+"*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// ---- The node's side ----

func hibernatePrefix(id string) string { return "sandboxes/" + id + "/hibernate/" }

// loadHibernated takes back the sandboxes that the node before this one left
// hibernated, and clears what else it left. A record that can't be used costs
// only its own sandbox, and one that can't be read stays where it is, with its
// snapshot, for the operator.
func (n *Node) loadHibernated() {
	s := n.records
	records, stale, err := s.open()
	if err == nil {
		n.meter = newMeter(filepath.Join(n.cfg.StateDir, "usage.json"), n.log)
	}
	var key []byte
	if err == nil && len(records) > 0 {
		key, err = s.key(false)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errBadKey) {
			n.log.Error("the hibernated sandboxes can't be decrypted", "key", s.keyPath, "err", err)
			key, err = nil, nil
		}
	}
	if err != nil {
		s.err = fmt.Errorf("hibernated sandboxes: %w", err)
		n.log.Error("can't tell which hibernated sandboxes this node has: none will be resumed or hibernated until this is fixed and the node restarted", "dir", s.dir, "err", err)
		return
	}
	loaded := n.readRecords(key, records)

	keep := n.loadMoves(records) // whose snapshots stay
	for i, id := range records {
		keep[id] = true
		r, err := loaded[i].r, loaded[i].err
		if err != nil {
			n.log.Error("hibernated sandbox lost: its record can't be read; the record and the snapshot are left in place",
				"sandbox", id, "record", s.path(id, recordSuffix), "snapshot", hibernatePrefix(id), "err", err)
			continue
		}
		moving := n.moves.of(id) != nil // then its other node may have used the snapshot
		if err := loaded[i].snapshotErr; errors.Is(err, snapshot.ErrNotFound) && !moving {
			n.log.Error("hibernated sandbox lost: its snapshot is not in the store", "sandbox", id)
			delete(keep, id)
			if err := s.invalidate(id); err != nil {
				n.log.Warn("could not remove a record", "sandbox", id, "err", err)
				continue
			}
			stale = append(stale, id)
			continue
		} else if err != nil && !moving {
			n.log.Warn("could not check the snapshot of a hibernated sandbox", "sandbox", id, "err", err)
		}
		n.adopt(id, r)
	}
	n.clearLeftovers(stale, keep)
	if c := n.Count(); c > 0 {
		n.log.Info("hibernated sandboxes of the previous run are back", "count", c)
	}
}

// loadedRecord is a record, or why it can't be read, and what snapshotExists
// says about its snapshot.
type loadedRecord struct {
	r                *hibernateRecord
	err, snapshotErr error
}

// readRecords reads the records of ids and looks for their snapshots, for at
// most loadTimeout. The answers are in the order of ids.
func (n *Node) readRecords(key []byte, ids []string) []loadedRecord {
	ctx, cancel := context.WithTimeout(context.Background(), loadTimeout)
	defer cancel()
	loaded := make([]loadedRecord, len(ids))
	var wg sync.WaitGroup
	places := make(chan struct{}, loadParallel)
	for i, id := range ids {
		places <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-places; wg.Done() }()
			l := &loaded[i]
			if key == nil {
				l.err = errors.New("no key")
				return
			}
			if l.r, l.err = n.records.read(key, id); l.err == nil {
				if n.cfg.From == nil { // else it was there a moment ago
					l.snapshotErr = n.snapshotExists(ctx, id, l.r.Manifest)
				}
			}
		}()
	}
	wg.Wait()
	return loaded
}

// notHere is the answer about a sandbox that the node doesn't have. "Not found"
// makes the gateway forget it, so that is not said while it may be one of those
// whose records could not be read.
func (n *Node) notHere() error {
	if n.records != nil && n.records.err != nil {
		return publicError("the node can't read its hibernated sandboxes; its log says why")
	}
	return runtime.ErrNotFound
}

// adopt makes a record a sandbox of this node. It takes a place on the node
// even when that goes over the capacity: it was there first.
func (n *Node) adopt(id string, r *hibernateRecord) {
	if err := n.canRestore(r.Manifest); err != nil {
		n.log.Warn("this node can't resume one of its hibernated sandboxes", "sandbox", id, "err", err)
	}
	e, err := n.recordedEntry(id, r)
	if err != nil {
		n.log.Error("the CA of a sandbox that was moving is lost: programs that run in it may not trust the new one", "sandbox", id, "err", err)
	}
	e.recorded = true
	// An older version may have written it, and does not say when a sandbox wakes: the
	// row may still have a sleep from before that.
	e.nap.loose = r.Sleep == "" && n.hadKeys()
	if k := n.moves.of(id); k != nil && k.State == proto.StateRunning {
		e.hold()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sbx[id] = e
}

// recordedEntry is a hibernated sandbox as its record has it. With an error it
// has another CA.
func (n *Node) recordedEntry(id string, r *hibernateRecord) (*entry, error) {
	proxy, err := egress.New(id, r.Egress), error(nil)
	if len(r.CA) > 0 {
		var same *egress.Proxy
		if same, err = egress.NewWithCA(id, r.Egress, r.CA); err == nil {
			proxy = same
		}
	}
	e := n.newEntryWith(id, r.Egress, proxy)
	e.setSpec(r.Spec)
	e.vmID.Store(r.Spec.ID)
	e.manifest = r.Manifest
	e.carried = len(r.CA) > 0 || len(r.Leases) > 0
	e.leases.restore(r.Leases)
	e.lastActive.Store(r.LastActive.UnixNano())
	e.egressIn, e.egressOut = r.EgressIn, r.EgressOut
	e.idle = r.IdleLimits
	e.takePause(r.PausedBy)
	e.auth, e.authOut = r.Auth, len(r.Auth) > 0
	e.nap = nap{id: r.Sleep, at: r.SleepAt, n: r.SleepAt, tell: r.Sleep != "", litter: r.Sleep != "", unsure: r.Sleep != ""}
	e.state.set(proto.StateHibernated)
	return e, err
}

// snapshotExists returns snapshot.ErrNotFound only when the store says that a
// part is missing, not when it can't answer.
func (n *Node) snapshotExists(ctx context.Context, id string, m *snapshot.Manifest) error {
	if n.cfg.Snapshots == nil {
		return errors.New("the node has no snapshot store")
	}
	for _, key := range snapshotKeys(id, m) {
		if _, err := n.cfg.Snapshots.Stat(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

func snapshotKeys(id string, m *snapshot.Manifest) []string {
	keys := append([]string{hibernatePrefix(id) + "manifest.json"}, m.Keys()...)
	sort.Strings(keys)
	return keys
}

// clearLeftovers deletes the snapshots that nobody may resume: those with a
// mark and, in a store of the node's own, those of sandboxes without a record.
// What fails keeps its mark for the next start. A node that takes over only lists
// them before it owns anything, and deletes them beside what it serves then: no
// new sandbox has the id of one that was.
func (n *Node) clearLeftovers(stale []string, keep map[string]bool) {
	if n.cfg.Snapshots == nil {
		return
	}
	tree, _ := n.cfg.Snapshots.(snapshot.TreeStore)
	var ids []string
	if tree != nil && n.cfg.SnapshotsPrivate {
		var err error
		if ids, err = tree.Subtrees("sandboxes"); err != nil {
			n.log.Warn("could not look for leftover snapshots", "err", err)
		}
	}
	if n.couldShare() && n.hadKeys() {
		// Others can take a sandbox from there: a gateway says first whose they are.
		n.naps.marked = slices.DeleteFunc(slices.Clone(stale), func(id string) bool { return keep[id] })
		return
	}
	gone := func(id string) bool { return keep[id] }
	stale, ids = slices.DeleteFunc(stale, gone), slices.DeleteFunc(ids, gone)
	clear := func() {
		ctx, cancel := context.WithTimeout(context.Background(), loadTimeout)
		defer cancel()
		for _, id := range slices.Concat(stale, ids) {
			var err error
			if tree != nil {
				err = tree.RemoveTree("sandboxes/" + id) // half-written blobs too
			} else {
				err = n.DeleteSnapshotPrefix(ctx, "sandboxes/"+id+"/")
			}
			if err == nil && slices.Contains(stale, id) {
				err = n.records.forget(id)
			}
			if err != nil {
				n.log.WarnContext(ctx, "could not delete the snapshot of a lost sandbox: the next start tries again", "sandbox", id, "err", err)
			}
		}
	}
	if n.cfg.From != nil {
		n.ownLater(func() { go clear() })
		return
	}
	clear()
}

// record saves what another process needs to resume e, whose snapshot is
// complete, with this policy. Caller holds e.op.
func (n *Node) record(e *entry, policy *proto.EgressPolicy, spec runtime.Spec) error {
	r, err := n.recordOf(e, policy, spec)
	if err != nil {
		return err
	}
	done, err := n.shareRecord(e, r)
	if err != nil {
		return err
	}
	err = n.records.save(e.id, r)
	done(err == nil)
	if err == nil {
		e.recorded = true
	}
	return err
}

func (n *Node) recordOf(e *entry, policy *proto.EgressPolicy, spec runtime.Spec) (*hibernateRecord, error) {
	spec.EgressAddr = "" // of this process
	v := n.view(e)
	r := &hibernateRecord{
		Spec: spec, Egress: policy, Manifest: e.manifest,
		LastActive: v.LastActive, EgressIn: v.EgressBytesIn, EgressOut: v.EgressBytesOut,
		IdleLimits: e.idle, Auth: e.auth, PausedBy: e.recordedPause(),
	}
	if e.carried {
		var err error
		if r.CA, err = e.proxy.CAState(); err != nil {
			return nil, err
		}
		r.Leases = e.leases.until
	}
	return r, nil
}

// beginHibernation says on disk that e's snapshot is being written. Caller holds
// e.op.
func (n *Node) beginHibernation(e *entry) error {
	if n.records == nil {
		return nil
	}
	e.recorded = false
	if err := n.records.begin(e.id); err != nil {
		return err
	}
	n.records.step("marked")
	return nil
}

// recordHibernation makes the finished snapshot of e, then its record, last
// through a crash of the machine. Caller holds e.op.
func (n *Node) recordHibernation(ctx context.Context, e *entry) error {
	if n.records == nil || e.recorded {
		return nil
	}
	if s, ok := n.cfg.Snapshots.(snapshot.Syncer); ok {
		if err := s.Sync(ctx, snapshotKeys(e.id, e.manifest)); err != nil {
			return err
		}
	}
	n.records.step("snapshot on disk")
	return n.record(e, e.policy, e.spec)
}

// canRestore refuses a snapshot that this node's runtime can't resume, which
// happens when the operator changed it between two runs. The sandbox stays
// hibernated for when the old one is back. Another Firecracker version isn't
// refused here: Firecracker itself knows which snapshots it can load.
func (n *Node) canRestore(m *snapshot.Manifest) error {
	if name := n.cfg.Runtime.Name(); m.Runtime != name {
		return publicError(fmt.Sprintf("sandbox was hibernated with the runtime %q and its node now has %q", m.Runtime, name))
	}
	if t := n.cpuTemplate(); m.CPUTemplate != t {
		return publicError(fmt.Sprintf("sandbox was hibernated with the cpu_template %q and its node now has %q", m.CPUTemplate, t))
	}
	return nil
}

// aboutToRun invalidates e's record, before its guest can run or its snapshot
// goes. didNotRun, for when the guest did not run after all, puts it back; if
// that fails, the reaper writes it again. ends: e goes for good. Caller holds e.op,
// for both.
func (n *Node) aboutToRun(ctx context.Context, e *entry, ends bool) (didNotRun func(), err error) {
	if n.records == nil {
		return func() {}, nil
	}
	if err := n.awake(ctx, e, ends); err != nil {
		return nil, err
	}
	if err := n.records.invalidate(e.id); err != nil {
		return nil, fmt.Errorf("node: hibernation record: %w", err)
	}
	if !e.recorded {
		return func() {}, nil
	}
	e.recorded = false
	return func() { n.recordAgain(e) }, nil
}

func (n *Node) recordAgain(e *entry) {
	if err := n.records.revalidate(e.id); err != nil {
		n.log.Error("a hibernated sandbox has no record", "sandbox", e.id, "err", err)
		return
	}
	e.recorded = true
	n.kickSleeps() // the bucket needs a new one
}

// leave ends this process's part in a sandbox that the next one resumes. It
// reports whether e is one. Caller holds e.op.
func (n *Node) leave(ctx context.Context, e *entry) (bool, error) {
	if n.records == nil {
		return false, nil
	}
	if e.state.get() == proto.StateHibernated && !e.recorded {
		if err := n.recordHibernation(ctx, e); err != nil {
			n.log.ErrorContext(ctx, "hibernated sandbox lost: its record can't be saved", "sandbox", e.id, "err", err)
		}
	}
	if !e.recorded {
		return false, nil
	}
	var err error
	if e.state.get() == proto.StatePaused {
		// Hibernated but for this step.
		if err = n.cfg.Runtime.Destroy(ctx, e.vm()); errors.Is(err, runtime.ErrNotFound) {
			err = nil
		}
		e.state.set(proto.StateHibernated)
		err = errors.Join(err, n.unkeep(e))
	}
	err = errors.Join(err, n.clearLeftover(ctx, e))
	n.stopProxy(e)
	e.guestRT.CloseIdleConnections()
	return true, err
}
