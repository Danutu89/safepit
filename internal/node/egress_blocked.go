package node

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// maxBlockedWithin bounds ?within_ms, so that it can't overflow a Duration.
const maxBlockedWithin = 1 << 40

// EgressBlocked returns what the egress proxy of a sandbox refused, the latest
// first: in the last within, or all it keeps for 0. Like the exec history it
// touches nothing: a paused sandbox stays paused, and it is not activity.
func (n *Node) EgressBlocked(id string, within time.Duration) ([]proto.BlockedHost, error) {
	if err := n.gone(id); err != nil {
		return nil, err
	}
	e, ok := n.get(id)
	if !ok {
		return nil, n.notHere()
	}
	return e.proxy.Blocked(within), nil
}

func (n *Node) handleEgressBlocked(w http.ResponseWriter, r *http.Request) {
	var within time.Duration
	if s := r.URL.Query().Get("within_ms"); s != "" {
		ms, err := strconv.ParseInt(s, 10, 64)
		if err != nil || ms < 0 || ms > maxBlockedWithin {
			writeErr(w, http.StatusBadRequest, errors.New("within_ms must be a number of milliseconds, 0 or more"))
			return
		}
		within = time.Duration(ms) * time.Millisecond
	}
	list, err := n.EgressBlocked(r.PathValue("id"), within)
	n.reply(w, r, list, err)
}
