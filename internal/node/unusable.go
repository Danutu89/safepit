package node

import (
	"context"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// A VM that still runs, but whose record this node can't use, is not destroyed:
// the record may be from a newer version, or the key may come back. The sandbox
// is in the state error, with the reason. Nobody can use it, no proxy listens
// for it, so it has no network, and it keeps its place, its name and what the
// runtime gave it. The node changes neither the VM nor the record: the next one
// that can read it adopts the sandbox as usual. Its owner may delete it.

// recordError is a record that can't be used. Its text is for the client: it
// has nothing of the host, nor of what is in the record.
type recordError struct {
	reason string
	r      *runningRecord // nil when it could not be read, or not all of it
}

func (e *recordError) Error() string { return e.reason }

// unusable says why nobody can use e, "" when that isn't so.
func (e *entry) unusable() string {
	if why := e.badRecord.Load(); why != nil {
		return *why
	}
	return ""
}

func (e *entry) refuseUnusable() error {
	why := e.unusable()
	if why == "" {
		return nil
	}
	return conflictError("sandbox " + e.id + " can't be used: " + why +
		". It still runs, without a network. A version of Safepit on its node that can read the record takes it back; or delete the sandbox")
}

// spare makes a sandbox of this node of the VM whose record can't be used. It
// returns false when there is no such VM.
func (n *Node) spare(k runtime.Keeper, id string, why *recordError) bool {
	var kept *runtime.Kept
	names := []string{id, otherVM(id, id)}
	if r := why.r; r != nil && r.VM != nil && isVMOf(r.Spec.ID, id) {
		kept, names = r.VM, []string{r.Spec.ID}
	}
	if !k.Spare(id, kept, names...) {
		return false
	}
	e := n.newEntry(id, nil)
	e.touch()
	if r := why.r; r != nil {
		e.egressIn, e.egressOut = r.EgressIn, r.EgressOut
		if !r.LastActive.IsZero() {
			e.lastActive.Store(r.LastActive.UnixNano())
		}
	}
	e.badRecord.Store(&why.reason)
	e.state.set(proto.StateError)
	n.tell(context.Background(), e, proto.EventSandboxError, why.reason)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sbx[id] = e
	return true
}

// isVMOf reports whether vm is one of the two names in the runtime that the
// sandbox id has.
func isVMOf(vm, id string) bool { return vm == id || vm == otherVM(id, id) }
