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

// takesNew reports whether n may get sandboxes that it doesn't have yet. Those
// that it has don't ask.
func takesNew(n store.Node) bool {
	return !n.Cordoned && n.State != proto.NodeDraining && !allSleep(n) && !TooOld(n)
}

// whyNone adds to an error that no node on that side took a sandbox what the
// owner of the nodes can do about it.
func whyNone(nodes []store.Node, on side) string {
	var old, asleep []string
	for _, n := range nodes {
		switch {
		case !on.has(n) || n.State == "revoked" || time.Since(n.LastHeartbeat) > NodeTTL:
		case TooOld(n):
			old = append(old, n.ID)
		case allSleep(n):
			asleep = append(asleep, n.ID)
		}
	}
	why := ""
	if slices.Sort(old); len(old) > 0 {
		why += "; the version of Safepit on " + strings.Join(old, ", ") + " is too old for new sandboxes: upgrade it"
	}
	if slices.Sort(asleep); len(asleep) > 0 {
		why += "; all sandboxes sleep for a restart of " + strings.Join(asleep, ", ")
	}
	return why
}
