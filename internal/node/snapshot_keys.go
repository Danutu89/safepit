package node

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// The keys that snapshots in a bucket are sealed with
// (docs/design/SEALED-SNAPSHOTS.md). The gateway has them all. A node asks for that
// of a sandbox when it first needs it, and keeps it until the sandbox is gone from
// here, so that it can sleep and wake while no gateway answers:
//
//	<StateDir>/snapshot-keys/<id>.key    encrypted with the hibernate-key
//
// The keys of named snapshots and of forks come with the calls about them, and are
// never written down.

const (
	keysDirName = "snapshot-keys"
	keySuffix   = ".key"
	keyHeader   = "Safepit snapshot key v1\n"

	// askKeyTimeout bounds the wait for the gateway, which others may wait behind.
	askKeyTimeout = 5 * time.Second
	// askKeyPause is how long nobody is asked again after a gateway did not answer.
	askKeyPause = 5 * time.Second
)

// sealing is a store that keeps snapshots where others may read them. One on a disk
// of the node's own isn't: the sandbox's live disk lies next to it.
type sealing interface {
	Seal(key []byte, space string) (*snapshot.Sealed, error)
}

var _ sealing = (*snapshot.S3)(nil)

// errNoKeyYet: the gateway has to be asked for a key, and doesn't answer now.
var errNoKeyYet = errors.New("node: the gateway gives no key for the snapshots of the sandbox now")

type sandboxKeys struct {
	link atomic.Pointer[JoinConfig] // to the gateway, once there is one

	mu     sync.Mutex
	known  map[string]proto.SnapshotKey
	had    bool      // some gateway has given a key
	silent time.Time // when a gateway last did not answer
}

// askGateway calls the gateway about this node.
func (n *Node) askGateway(ctx context.Context, path string, in, out any) error {
	jc := n.keys.link.Load()
	if jc == nil {
		return errNoGateway
	}
	return postJSON(ctx, jc.client(), jc.GatewayURL+"/internal/v1/nodes/"+n.cfg.ID+path, n.currentToken(), in, out)
}

var errNoGateway = errors.New("node: it has no gateway")

// unknownCall reports whether err is the answer of a gateway that is older than the
// call.
func unknownCall(err error) bool {
	var se *statusErr
	return errors.As(err, &se) && se.code == http.StatusNotFound && strings.Contains(se.msg, "page not found")
}

// sandboxKey returns the key of a sandbox that is this node's, or is about to be.
// It is nil when snapshots stay as they are: in a store of the node's own, or with a
// gateway that knows no keys, unless there was one that did.
func (n *Node) sandboxKey(ctx context.Context, id string) (proto.SnapshotKey, error) {
	if _, ok := n.cfg.Snapshots.(sealing); !ok {
		return nil, nil
	}
	if key, err := n.keptKey(id); key != nil || err != nil {
		return key, err
	}
	n.keys.mu.Lock()
	quiet := time.Since(n.keys.silent) < askKeyPause
	n.keys.mu.Unlock()
	if quiet {
		return nil, errNoKeyYet
	}
	actx, cancel := context.WithTimeout(ctx, askKeyTimeout)
	defer cancel()
	var got proto.SnapshotKeys
	err := n.askGateway(actx, "/snapshot-keys", proto.SnapshotKeysRequest{Sandboxes: []string{id}}, &got)
	if (unknownCall(err) || err == errNoGateway) && !n.hadKeys() {
		return nil, nil
	}
	if err != nil {
		if ctx.Err() == nil {
			n.keys.mu.Lock()
			n.keys.silent = time.Now()
			n.keys.mu.Unlock()
			n.log.WarnContext(ctx, "no key for the snapshots of a sandbox: it can't hibernate until the gateway gives one", "sandbox", id, "err", err)
		}
		return nil, errNoKeyYet
	}
	key := got.Keys[id]
	if len(key) != snapshot.KeySize {
		return nil, fmt.Errorf("node: the gateway says that the sandbox %s is not this node's", id)
	}
	if err := n.keepKey(id, key); err != nil {
		return nil, fmt.Errorf("node: the key for the snapshots of a sandbox: %w", err)
	}
	return key, nil
}

func (n *Node) keyPath(id string) string {
	return filepath.Join(n.cfg.StateDir, keysDirName, id+keySuffix)
}

// hadKeys reports whether a gateway has ever given this node a key: from then on it
// writes nothing plain, whatever an older gateway says.
func (n *Node) hadKeys() bool {
	n.keys.mu.Lock()
	defer n.keys.mu.Unlock()
	if !n.keys.had && n.records != nil {
		_, err := os.Stat(filepath.Join(n.cfg.StateDir, keysDirName))
		n.keys.had = !errors.Is(err, fs.ErrNotExist)
	}
	return n.keys.had
}

// keptKey returns nil if the node has none. One that is there but can't be read is
// an error, and is never replaced.
func (n *Node) keptKey(id string) (proto.SnapshotKey, error) {
	n.keys.mu.Lock()
	defer n.keys.mu.Unlock()
	if key := n.keys.known[id]; key != nil {
		return key, nil
	}
	if n.records == nil || !validRecordID(id) {
		return nil, nil
	}
	b, err := os.ReadFile(n.keyPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var key, with []byte
	if err == nil {
		with, err = n.records.key(false)
	}
	if err == nil {
		key, err = unsealWith(with, keyHeader, id, b)
	}
	if err == nil && len(key) != snapshot.KeySize {
		err = errBadKey
	}
	if err != nil {
		return nil, fmt.Errorf("node: the key for the snapshots of a sandbox (%s): %w", n.keyPath(id), err)
	}
	n.keys.remember(id, key)
	return key, nil
}

// remember needs mu.
func (k *sandboxKeys) remember(id string, key proto.SnapshotKey) {
	if k.known == nil {
		k.known = map[string]proto.SnapshotKey{}
	}
	k.known[id], k.had = key, true
}

func (n *Node) keepKey(id string, key proto.SnapshotKey) error {
	n.keys.mu.Lock()
	defer n.keys.mu.Unlock()
	if n.records != nil {
		if n.records.err != nil {
			return n.records.err
		}
		if !validRecordID(id) {
			return fmt.Errorf("sandbox id %q can't name a file", id)
		}
		with, err := n.records.key(true)
		if err != nil {
			return err
		}
		b, err := sealWith(with, keyHeader, id, key)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(n.cfg.StateDir, keysDirName), 0o700); err != nil {
			return err
		}
		if err := writeDurable(n.keyPath(id), b, os.Rename); err != nil {
			return err
		}
	}
	n.keys.remember(id, key)
	return nil
}

// dropKey forgets the key of a sandbox that is no longer here.
func (n *Node) dropKey(id string) {
	n.keys.mu.Lock()
	defer n.keys.mu.Unlock()
	delete(n.keys.known, id)
	if n.records == nil || !validRecordID(id) {
		return
	}
	if err := os.Remove(n.keyPath(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		n.log.Warn("the key of a sandbox that is gone is still there", "sandbox", id, "err", err)
	}
}

// findKeys drops, once this node owns its directory, the keys of sandboxes that
// the last process did not get to.
func (n *Node) findKeys() {
	if n.records == nil || n.records.err != nil {
		return
	}
	clear := func() {
		paths, _ := filepath.Glob(filepath.Join(n.cfg.StateDir, keysDirName, "*"+keySuffix))
		for _, path := range paths {
			id := strings.TrimSuffix(filepath.Base(path), keySuffix)
			if _, here := n.get(id); !here && !n.records.names(id) && n.moves.of(id) == nil {
				n.dropKey(id)
			}
		}
	}
	if n.cfg.From != nil {
		n.ownLater(clear)
		return
	}
	clear()
}

// names reports whether a file here is about the sandbox, also one that could not
// be read.
func (s *hibernateStore) names(id string) bool {
	for _, suffix := range []string{recordSuffix, staleSuffix} {
		if _, err := os.Lstat(s.path(id, suffix)); err == nil {
			return true
		}
	}
	return false
}

// sealed is the store for what is under space, a prefix like "sandboxes/<id>/":
// with a key, a bucket is seen through it.
func (n *Node) sealed(key proto.SnapshotKey, space string) (snapshot.SnapshotStore, *snapshot.Sealed, error) {
	s, ok := n.cfg.Snapshots.(sealing)
	if !ok || len(key) == 0 {
		return n.cfg.Snapshots, nil, nil
	}
	v, err := s.Seal(key, space)
	return v, v, err
}

// storeToWrite is the store for a new snapshot under space.
func (n *Node) storeToWrite(key proto.SnapshotKey, space string) (snapshot.SnapshotStore, error) {
	store, v, err := n.sealed(key, space)
	if err != nil || v == nil {
		return store, err
	}
	return v.New(), nil
}

// readManifest reads the manifest under prefix, and returns it with the store to
// read the rest from. With a key, only a snapshot that is sealed with it will do.
func (n *Node) readManifest(ctx context.Context, key proto.SnapshotKey, prefix string) (snapshot.SnapshotStore, *snapshot.Manifest, error) {
	store, v, err := n.sealed(key, prefix)
	if err != nil {
		return nil, nil, err
	}
	m, err := snapshot.GetManifest(ctx, store, prefix)
	if err == nil && v != nil {
		store, err = v.Of(m)
	}
	if err != nil {
		return nil, nil, err
	}
	return store, m, nil
}

// storeToSleep is where the next snapshot of e goes.
func (n *Node) storeToSleep(ctx context.Context, e *entry) (snapshot.SnapshotStore, error) {
	if e.dropping != nil {
		select {
		case <-e.dropping:
			e.dropping = nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	key, err := n.sandboxKey(ctx, e.id)
	if err != nil {
		return nil, err
	}
	return n.storeToWrite(key, sandboxSpace(e.id))
}

// storeOf is where e's snapshot is, which e.manifest describes: what this node knows
// of it decides whether it is sealed, never the bucket.
func (n *Node) storeOf(ctx context.Context, e *entry) (snapshot.SnapshotStore, error) {
	if e.manifest == nil || e.manifest.Run == "" {
		return n.cfg.Snapshots, nil
	}
	key, err := n.sandboxKey(ctx, e.id)
	if err != nil {
		return nil, err
	}
	_, v, err := n.sealed(key, sandboxSpace(e.id))
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, snapshot.ErrNeedsKey
	}
	return v.Of(e.manifest)
}

func sandboxSpace(id string) string { return "sandboxes/" + id + "/" }

// passing is store for a snapshot that only this process reads, and soon deletes: in
// a bucket it is sealed with a key that nobody else ever has.
func (n *Node) passing(store snapshot.SnapshotStore, prefix string) (snapshot.SnapshotStore, error) {
	s, ok := store.(sealing)
	if !ok {
		return store, nil
	}
	key := make([]byte, snapshot.KeySize)
	rand.Read(key)
	v, err := s.Seal(key, prefix)
	if err != nil {
		return nil, err
	}
	return v.New(), nil
}

// dropWhenRead deletes the snapshot that came for e with a key for the way, once
// all of its memory is here: nobody can use it again. The next snapshot of e waits
// for that, which could not tell its own blocks from these before. What a process
// that stops leaves there goes with the sandbox. Caller holds e.op.
func (n *Node) dropWhenRead(e *entry, prefix string) {
	vm, done := e.vm(), make(chan struct{})
	e.dropping = done
	go func() {
		defer close(done)
		if ml, ok := n.cfg.Runtime.(runtime.MemoryLoader); ok && ml.WaitMemory(context.Background(), vm) != nil {
			return
		}
		if !n.moved() {
			n.cleanupSnapshotPrefix(prefix)
		}
	}()
}
