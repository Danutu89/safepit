package main

import (
	"fmt"
	"io"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// queueSeconds is --queue for proto.CreateSandboxRequest.QueueSec.
func queueSeconds(d time.Duration) (int, error) {
	if d != 0 && (d < proto.MinQueueSec*time.Second || d > proto.MaxQueueSec*time.Second) {
		return 0, fmt.Errorf("--queue must be from 1m to 24h")
	}
	return int(d / time.Second), nil
}

// sayQueued says so when sb has not started yet. The id alone doesn't tell.
func sayQueued(w io.Writer, sb proto.Sandbox) {
	if sb.Queue != nil {
		fmt.Fprintf(w, "waits for a free place, number %d in the queue, until %s; sp ls shows when it runs, sp rm %s takes it out\n",
			sb.Queue.Position, sb.Queue.ExpiresAt.Local().Format("2006-01-02 15:04"), sanitizeCell(sb.ID))
	}
}
