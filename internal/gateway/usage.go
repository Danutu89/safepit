package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// maxUsagePeriod bounds one question.
const maxUsagePeriod = 366 * 24 * time.Hour

// takeUsage records what a node counted, and reports whether all of it is in
// the store: until then the node says it again.
func (s *Server) takeUsage(ctx context.Context, n store.Node, u *proto.NodeUsage) bool {
	nodeID := n.ID
	if u == nil || len(u.Totals) == 0 {
		return false
	}
	if u.Source == "" || len(u.Source) > 64 || !storableText(u.Source) {
		s.log.WarnContext(ctx, "a node sent usage without a usable source", "node", nodeID)
		return false
	}
	totals := make([]store.UsageTotal, 0, len(u.Totals))
	for _, t := range u.Totals {
		// Asking the node to say these again wouldn't make them better.
		if t.SandboxID == "" || !storableText(t.SandboxID) || !storableInt(t.VCPUs) || !storableInt(t.MemoryMiB) || !storableInt(int(t.Hour.Unix()/3600)) ||
			t.VCPUs < 0 || t.MemoryMiB < 0 || t.ActiveMs < 0 || t.EgressBytesIn < 0 || t.EgressBytesOut < 0 {
			s.log.WarnContext(ctx, "a node sent a total that can't be right", "node", nodeID, "total", t)
			continue
		}
		if n.OwnerID != "" && !believable(&t) {
			continue
		}
		totals = append(totals, store.UsageTotal{SandboxID: t.SandboxID, Hour: t.Hour, VCPUs: t.VCPUs, MemoryMiB: t.MemoryMiB,
			Used: store.Used{ActiveMs: t.ActiveMs, BytesIn: t.EgressBytesIn, BytesOut: t.EgressBytesOut}})
	}
	from := store.UsageSource{Name: nodeID + "/" + u.Source}
	if n.OwnerID != "" {
		// Each source is rows of its own, so such a node has one. When it loses its
		// count, what it says within that hour counts once it is over the last.
		from = store.UsageSource{Name: nodeID + "/", OwnNode: nodeID}
	}
	if err := s.cfg.Store.AddUsage(ctx, from, totals, time.Now()); err != nil {
		s.log.WarnContext(ctx, "what a node counted is not recorded, it will say it again", "node", nodeID, "err", err)
		return false
	}
	return true
}

// Bounds for what a node of an owner says, so that no sum with it overflows and
// nothing of it fills the store.
const (
	ownUsageSince  = 31 * 24 * time.Hour
	ownUsageEgress = 1 << 42 // 4 TiB: an hour at 10 Gbit/s
)

// believable cuts t down to what a sandbox can use within an hour. Hours that
// are too long ago, or not there yet, are nothing.
func believable(t *proto.UsageTotal) bool {
	now := time.Now()
	if t.Hour.Before(now.Add(-ownUsageSince)) || t.Hour.After(now.Add(time.Hour)) {
		return false
	}
	t.VCPUs, t.MemoryMiB = min(t.VCPUs, proto.MaxVCPUs), min(t.MemoryMiB, proto.MaxMemoryMiB)
	t.ActiveMs = min(t.ActiveMs, time.Hour.Milliseconds())
	t.EgressBytesIn, t.EgressBytesOut = min(t.EgressBytesIn, ownUsageEgress), min(t.EgressBytesOut, ownUsageEgress)
	return true
}

// usageOfSandbox is what the owner's clients see of a sandbox, nil when nobody
// counts it.
func (s *Server) usageOfSandbox(ctx context.Context, sb store.Sandbox) *proto.SandboxUsage {
	u, err := s.cfg.Store.UsageOfSandbox(ctx, sb.ID)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "the usage of a sandbox can't be read", "sandbox", sb.ID, "err", err)
		}
		return nil
	}
	if u.At.IsZero() {
		n, err := s.cfg.Store.GetNode(ctx, sb.NodeID)
		if err != nil || !nodeCan(n, proto.NodeFeatureUsage) {
			return nil
		}
		u.At = sb.CreatedAt
	}
	return &proto.SandboxUsage{ActiveMs: u.ActiveMs, EgressBytesIn: u.BytesIn, EgressBytesOut: u.BytesOut, AsOf: u.At}
}

// usageCursor is the last item of a page.
type usageCursor struct {
	Owner   string `json:"o"`
	Sandbox string `json:"s,omitempty"`
	Start   int64  `json:"t,omitempty"`
	OwnNode bool   `json:"n,omitempty"`
}

func usageQuery(v url.Values) (q store.UsageQuery, err error) {
	hour := func(name string) (t time.Time) {
		if err != nil {
			return t
		}
		if t, err = time.Parse(time.RFC3339, v.Get(name)); err != nil || !t.Equal(t.Truncate(time.Hour)) || t.Year() < 1970 || t.Year() > 9999 {
			err = badBody("%s must be a full hour, such as 2027-01-01T00:00:00Z", name)
		}
		return t.UTC()
	}
	q = store.UsageQuery{From: hour("from"), To: hour("to"), Owner: v.Get("owner"), SandboxID: v.Get("sandbox"), Limit: defaultPage}
	switch {
	case err != nil:
		return q, err
	case !q.From.Before(q.To):
		return q, badBody("to must be after from")
	case q.To.Sub(q.From) > maxUsagePeriod:
		return q, badBody("from and to may be at most 366 days apart")
	case v.Has("owner") && !okOwner(q.Owner):
		return q, badBody("owner must be an owner id")
	case v.Has("sandbox") && (q.SandboxID == "" || !storableText(q.SandboxID)):
		return q, badBody("sandbox must be a sandbox id")
	}
	for _, by := range v["by"] {
		per := map[string]time.Duration{"hour": time.Hour, "day": 24 * time.Hour}[by]
		switch {
		case by == "sandbox":
			q.BySandbox = true
		case per == 0:
			return q, badBody("by must be sandbox, hour or day")
		case q.Per != 0 && q.Per != per:
			return q, badBody("by takes hour or day, not both")
		default:
			q.Per = per
		}
	}
	if l := v.Get("limit"); l != "" {
		if q.Limit, err = strconv.Atoi(l); err != nil || q.Limit < 1 || q.Limit > maxPage {
			return q, badBody("limit must be from 1 to %d", maxPage)
		}
	}
	if c := v.Get("cursor"); c != "" {
		var at usageCursor
		b, err := base64.RawURLEncoding.DecodeString(c)
		if err == nil {
			err = json.Unmarshal(b, &at)
		}
		if err != nil || at.Owner == "" || !storableText(at.Owner+at.Sandbox) {
			return q, badBody("cursor must be the %s of an earlier answer", proto.HeaderNextCursor)
		}
		q.After = &store.UsageItem{OwnerID: at.Owner, SandboxID: at.Sandbox, OwnNode: at.OwnNode}
		if at.Start != 0 {
			q.After.Start = time.Unix(at.Start, 0).UTC()
		}
	}
	return q, nil
}

func (s *Server) handleAdminUsage(w http.ResponseWriter, r *http.Request) {
	out, next, err := s.adminUsage(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if next != "" {
		w.Header().Set(proto.HeaderNextCursor, next)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) adminUsage(r *http.Request) (out proto.Usage, next string, err error) {
	q, err := usageQuery(r.URL.Query())
	if err != nil {
		return out, "", err
	}
	// Before the question: an answer that says it is final was final when it
	// was read.
	out = proto.Usage{From: q.From, To: q.To, FinalBefore: store.UsageFinalBefore(time.Now()), Items: []proto.UsageItem{}, UnmeteredIDs: []string{}}
	out.Final = !q.To.After(out.FinalBefore)
	most := q.Limit
	q.Limit++ // one more tells whether there is a next page
	items, err := s.cfg.Store.SumUsage(r.Context(), q)
	var pruned *store.UsagePrunedError
	if errors.As(err, &pruned) {
		return out, "", badBody("%s, because of --history-retention: from is too early", pruned.Error())
	}
	if err != nil {
		return out, "", s.storeErr(err)
	}
	if len(items) > most {
		items = items[:most]
		last := items[most-1]
		c := usageCursor{Owner: last.OwnerID, Sandbox: last.SandboxID, OwnNode: last.OwnNode}
		if !last.Start.IsZero() {
			c.Start = last.Start.Unix()
		}
		b, err := json.Marshal(c)
		if err != nil {
			return out, "", err
		}
		next = base64.RawURLEncoding.EncodeToString(b)
	}
	for _, it := range items {
		p := proto.UsageItem{OwnerID: it.OwnerID, SandboxID: it.SandboxID, OwnNode: it.OwnNode, ActiveMs: it.ActiveMs, VCPUMs: it.VCPUMs, MemoryMiBSec: it.MemoryMiBSec, DiskMiBSec: it.DiskMiBSec,
			EgressBytesIn: it.BytesIn, EgressBytesOut: it.BytesOut}
		if q.Per > 0 {
			p.Start = &it.Start
		}
		out.Items = append(out.Items, p)
	}
	nodes, err := s.cfg.Store.ListNodes(r.Context())
	if err != nil {
		return out, "", s.storeErr(err)
	}
	for _, n := range nodes {
		if n.State != "revoked" && n.Sandboxes > 0 && !nodeCan(n, proto.NodeFeatureUsage) {
			out.UnmeteredIDs = append(out.UnmeteredIDs, n.ID)
		}
	}
	slices.Sort(out.UnmeteredIDs)
	return out, next, nil
}
