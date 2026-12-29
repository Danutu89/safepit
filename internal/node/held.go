package node

import (
	"net/http"
	"slices"

	"github.com/Danutu89/safepit/internal/proto"
)

// held returns the ids of every sandbox this process holds, whatever its
// state. A sandbox is in it from before its runtime starts until it is
// destroyed or ended by itself. Unlike List it takes no sandbox's lock, so a slow create or
// restore does not delay it. It is nil, "can't say", when the records of the
// hibernated sandboxes could not be read: the gateway gives up for good what is
// missing from an answer.
func (n *Node) held() *[]string {
	if n.records != nil && n.records.err != nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	ids := make([]string, 0, len(n.sbx)) // never nil: that would mean "can't say"
	for id := range n.sbx {
		if _, ended := n.ended[id]; !ended {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return &ids
}

func (n *Node) handleHeld(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, proto.HeldSandboxes{SandboxIDs: n.held(), Ended: n.endedReasons(), States: n.states()})
}

// endedReasons tells why each sandbox that ended by itself did.
func (n *Node) endedReasons() map[string]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	reasons := make(map[string]string, len(n.ended))
	for id, s := range n.ended {
		reasons[id] = s.reason
	}
	return reasons
}
