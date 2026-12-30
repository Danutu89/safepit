package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/Danutu89/safepit/internal/proto"
)

// A volume is the second disk of the VM, which outlives it. The node says when to
// mount it, and unmounts it before another VM may: two at once would destroy its
// file system.

// handleVolume runs do with the path of a request.
func (s *Server) handleVolume(do func(path string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req proto.GuestVolumeRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if err := proto.CheckVolumePath(req.Path); err != nil {
			writeErr(w, http.StatusBadRequest, "path: "+err.Error())
			return
		}
		if !s.cfg.System {
			// The disks are those of the machine this runs on, not a sandbox's.
			writeErr(w, http.StatusConflict, "this sandbox has no disks of its own")
			return
		}
		s.volumeMu.Lock()
		defer s.volumeMu.Unlock()
		// The node gave up while an earlier one took its time, and may have given
		// the volume to another VM since.
		if r.Context().Err() != nil {
			return
		}
		if err := do(req.Path); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// MountVolume has the guest mount its second disk at path. It is no error when it
// is there already.
func (c *Client) MountVolume(ctx context.Context, path string) error {
	return c.volume(ctx, "mount", path)
}

// UnmountVolume has the guest give up its second disk, wherever it is mounted. It
// fails while something uses it.
func (c *Client) UnmountVolume(ctx context.Context, path string) error {
	return c.volume(ctx, "unmount", path)
}

// SyncVolume has the guest write what it has in memory of the volume at path.
func (c *Client) SyncVolume(ctx context.Context, path string) error {
	return c.volume(ctx, "sync", path)
}

func (c *Client) volume(ctx context.Context, what, path string) error {
	b, _ := json.Marshal(proto.GuestVolumeRequest{Path: path})
	return c.do(ctx, http.MethodPost, "/v1/system/volume/"+what, nil, bytes.NewReader(b), nil)
}
