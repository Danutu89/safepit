package guest

import (
	"errors"
	"net/http"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// An agent that runs on somebody's machine leaves its disk alone.
func TestTrimOnlyInAVM(t *testing.T) {
	s, c := newTestGuest(t)
	before := s.lastActivity.Load()
	res, err := c.Trim(t.Context(), proto.TrimRequest{LimitMs: 1000})
	if err != nil || res != (proto.TrimResponse{}) {
		t.Errorf("%+v %v, want that it isn't supported", res, err)
	}
	if s.lastActivity.Load() != before {
		t.Error("a trim counts as activity: it would keep the sandbox awake")
	}
}

func TestTrimRefuses(t *testing.T) {
	s, c := newTestGuest(t)
	s.cfg.System = true // no trim starts below
	code := func(limit int64) int {
		_, err := c.Trim(t.Context(), proto.TrimRequest{LimitMs: limit})
		var se *StatusError
		if !errors.As(err, &se) {
			t.Fatalf("limit %d: %v", limit, err)
		}
		return se.Code
	}
	if got := code(-1); got != http.StatusBadRequest {
		t.Errorf("a negative limit: %d", got)
	}
	s.trimMu.Lock()
	defer s.trimMu.Unlock()
	if got := code(1); got != http.StatusConflict {
		t.Errorf("a second trim beside one that runs: %d", got)
	}
}
