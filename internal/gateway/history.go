package gateway

import (
	"context"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// pruneHistoryEvery is how often the reaper deletes history past its retention.
const pruneHistoryEvery = time.Hour

// pruneHistorySoon deletes the usage events and the rows of destroyed sandboxes
// older than HistoryRetention, beside the reaper and one run at a time: the
// first one may have years to go through.
func (s *Server) pruneHistorySoon(ctx context.Context, now time.Time) {
	hs, ok := s.cfg.Store.(store.HistoryStore)
	if !ok || s.cfg.HistoryRetention <= 0 || now.Sub(s.historyPrunedAt) < pruneHistoryEvery {
		return
	}
	if !s.pruningHistory.CompareAndSwap(false, true) {
		return
	}
	s.historyPrunedAt = now
	go func() {
		defer s.pruningHistory.Store(false)
		n, err := hs.PruneHistory(ctx, now.Add(-s.cfg.HistoryRetention))
		if n != (store.Pruned{}) {
			s.log.InfoContext(ctx, "history: deleted what is past --history-retention", "usage_events", n.Usage, "sandboxes", n.Sandboxes, "usage_hours", n.Hours)
		}
		if err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "history: could not delete everything past --history-retention, will retry", "err", err)
		}
	}()
}
