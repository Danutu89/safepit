package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// stopSignals is what Ctrl-C and SIGTERM do to a server: the first one ends
// stop, for which running commands may still finish, and the second one ends
// now, which cuts them. After that they are left to the system: a third one
// kills a process that hangs, whatever it is at.
func stopSignals() (stop, now context.Context, done func()) {
	stop, endStop := context.WithCancel(context.Background())
	now, endNow := context.WithCancel(context.Background())
	c := make(chan os.Signal, 2)
	signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
	over := make(chan struct{})
	go func() {
		defer signal.Stop(c)
		for _, end := range []func(){endStop, endNow} {
			select {
			case <-c:
				end()
			case <-over:
				return
			}
		}
	}()
	return stop, now, func() { close(over); endStop(); endNow() }
}
