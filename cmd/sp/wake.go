package main

import (
	"context"
	"time"

	"github.com/Danutu89/safepit/internal/client"
)

// wakeTimeout bounds the request of wakeAhead, not the wake.
const wakeTimeout = 10 * time.Second

// wakeAhead asks the gateway to start waking sandbox id, while the command
// does what comes before its first call to it. Nothing waits for it, and a
// failure changes nothing: the first call wakes the sandbox anyway.
func wakeAhead(c *client.Client, id string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), wakeTimeout)
		defer cancel()
		_ = c.Wake(ctx, id)
	}()
}
