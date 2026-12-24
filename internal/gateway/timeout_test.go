package gateway

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// timeout_sec is multiplied into nanoseconds: a huge value overflowed into a
// past expires_at and the reaper destroyed the new sandbox at once.
func TestHugeTimeoutIsRefused(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	for _, v := range []int64{10_000_000_000, 9223372036854775807, maxTimeoutSec + 1} {
		rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{"timeout_sec":`+strconv.FormatInt(v, 10)+`}`)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("timeout_sec %d: got %d %s, want 400", v, rec.Code, rec.Body)
		}
	}
}
