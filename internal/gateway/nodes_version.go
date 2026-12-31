package gateway

import (
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/version"
)

// How old the version of a node may be. A node of an owner is upgraded by its
// owner, or not at all, and each version that is still in use is one more that
// the next one has to work with.
//
// The age is between the dates of two versions, that of the node and that of
// this server, and not how long ago the node's was made. So a server that nobody
// upgrades goes on with its nodes, however old both get.

// maxNodeMonths is by how much a node may be older than this server.
const maxNodeMonths = 6

// undatedNodes stands for the date of a node that says none: from this day on
// they do.
var undatedNodes = time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)

// serverBuilt is another one in tests.
var serverBuilt = version.Built

// TooOld reports whether n gets no new sandboxes for its version. A server that
// doesn't know its own date refuses none.
func TooOld(n store.Node) bool {
	own := serverBuilt()
	if own.IsZero() {
		return false
	}
	at := builtAt(n)
	if at.IsZero() {
		at = undatedNodes
	}
	return at.Before(own.AddDate(0, -maxNodeMonths, 0))
}

// builtAt is the date of the version of n, zero when it doesn't say.
func builtAt(n store.Node) time.Time {
	t, err := time.Parse(time.RFC3339, n.Built)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// storedBuilt is what a node says of that, as the store keeps it.
func storedBuilt(at string) string {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil || t.Year() < 2000 || t.Year() > 9999 {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// takesNew reports whether n, which may be offline, may get sandboxes that it
// doesn't have yet: not while it is closed until its entry test passed. Those
// that it has don't ask.
func takesNew(n store.Node) bool {
	return !n.Cordoned && n.State != proto.NodeDraining && n.State != proto.NodeClosed && !allSleep(n) && !TooOld(n)
}

// whyNone adds to an error that no node takes a sandbox what else there is to
// know: about the nodes that w may use, and no others. Only for those of the
// owner it has their names: nobody else can do anything about them.
func (w placing) whyNone(nodes []store.Node) string {
	var old, asleep []string
	for _, n := range nodes {
		switch {
		case !w.on.has(n) || !w.pools.Allows(n.Labels) || n.State == "revoked" || time.Since(n.LastHeartbeat) > NodeTTL:
		case TooOld(n):
			old = append(old, n.ID)
		case allSleep(n):
			asleep = append(asleep, n.ID)
		}
	}
	which := func(ids []string) string {
		if w.on == "" {
			return "some of them"
		}
		slices.Sort(ids)
		return strings.Join(ids, ", ")
	}
	why := ""
	if len(old) > 0 {
		why += "; the version of Safepit on " + which(old) + " is too old for new sandboxes"
		if w.on != "" {
			why += ": upgrade it"
		}
	}
	if len(asleep) > 0 {
		why += "; all sandboxes sleep for a restart of " + which(asleep)
	}
	return why
}
