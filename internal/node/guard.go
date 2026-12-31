package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
)

// What the owner of a sandbox may do, as far as the node has to see to it
// (proto.NodeGuard). The gateway says it, and says all of it again when anything
// changes.
//
// The next process of the node has it from a file of its own, as with the
// commands of run.go: a node from before would refuse a record with a field that
// it doesn't know, and with it the sandbox.
//
//	<StateDir>/guards/<id>.json

const (
	guardsDirName = "guards"
	guardSuffix   = ".json"
)

// noStartError refuses what would start a sandbox whose owner may start none.
type noStartError struct{ why proto.StartsBlocked }

func (e *noStartError) Error() string { return e.why.Message }

// mayStart is why e can't be started now. What runs already may be started again
// for a rebuild or a new size. Caller holds e.op.
func (e *entry) mayStart() error {
	if e.guard.NoStart == nil || e.state.get() == proto.StateRunning || e.rebuilding() != nil {
		return nil
	}
	return &noStartError{*e.guard.NoStart}
}

// SetGuard has g hold for a sandbox from now on.
func (n *Node) SetGuard(ctx context.Context, id string, g proto.NodeGuard) (*proto.NodeSandbox, error) {
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	if err := n.saveGuard(e.id, g); err != nil {
		return nil, err // the gateway tries again
	}
	e.guard = g
	return n.view(e), nil
}

func (n *Node) handleGuard(w http.ResponseWriter, r *http.Request) {
	var g proto.NodeGuard
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&g); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s, err := n.SetGuard(r.Context(), r.PathValue("id"), g)
	n.reply(w, r, s, err)
}

// ---- On disk ----

func (n *Node) guardPath(id string) string {
	return filepath.Join(filepath.Dir(n.records.dir), guardsDirName, id+guardSuffix)
}

// saveGuard writes g down for the sandbox id, or removes what is there when g
// says nothing.
func (n *Node) saveGuard(id string, g proto.NodeGuard) error {
	if n.records == nil || n.records.err != nil || !validRecordID(id) {
		return nil // then the sandbox ends with this process
	}
	path := n.guardPath(id)
	if g == (proto.NodeGuard{}) {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeDurable(path, b, os.Rename)
}

// dropGuard forgets what holds for a sandbox that has ended. Caller holds e.op.
func (n *Node) dropGuard(e *entry) {
	if err := n.saveGuard(e.id, proto.NodeGuard{}); err != nil {
		n.log.Warn("could not remove what holds for a sandbox that is gone", "sandbox", e.id, "err", err)
	}
}

// findGuards gives the sandboxes that New took back what holds for them, and
// deletes the files of the others as findRuns does.
func (n *Node) findGuards() {
	if n.records == nil || n.records.err != nil {
		return
	}
	dir := filepath.Dir(n.guardPath("x"))
	files, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			n.log.Warn("can't read what holds for the sandboxes", "dir", dir, "err", err)
		}
		return
	}
	for _, f := range files {
		path := filepath.Join(dir, f.Name())
		if id, ok := strings.CutSuffix(f.Name(), guardSuffix); ok && !strings.HasPrefix(f.Name(), recordTmp) {
			if e, here := n.get(id); here {
				b, err := os.ReadFile(path)
				if err == nil {
					err = json.Unmarshal(b, &e.guard)
				}
				if err != nil {
					n.log.Warn("what holds for a sandbox can't be read", "sandbox", id, "err", err)
				}
				continue
			}
			if _, err := os.Stat(n.records.path(id, recordSuffix)); err == nil {
				continue
			}
		}
		if err := os.Remove(path); err != nil {
			n.log.Warn("could not remove what holds for a lost sandbox", "file", f.Name(), "err", err)
		}
	}
}
