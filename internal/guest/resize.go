package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// growWait is how long the kernel may take to notice that its disk is bigger.
const growWait = 10 * time.Second

// handleSystemGrow makes the root filesystem fill a disk that was made bigger
// while the VM runs.
func (s *Server) handleSystemGrow(w http.ResponseWriter, r *http.Request) {
	var req proto.GrowRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.DiskBytes <= 0 {
		writeErr(w, http.StatusBadRequest, "disk_bytes must be positive")
		return
	}
	if !s.cfg.System {
		// The disk is that of the machine this runs on, not a sandbox's.
		writeErr(w, http.StatusConflict, "this sandbox has no disk of its own")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), growWait)
	defer cancel()
	if err := growRootfsTo(ctx, req.DiskBytes); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Grow has the guest fill a disk that is now this big.
func (c *Client) Grow(ctx context.Context, req proto.GrowRequest) error {
	b, _ := json.Marshal(req)
	return c.do(ctx, http.MethodPost, "/v1/system/grow", nil, bytes.NewReader(b), nil)
}
