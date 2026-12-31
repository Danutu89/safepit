package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/Danutu89/safepit/internal/app"
)

// checkDrain refuses the flags of a replica on a server that is none, and
// negative ones.
func checkDrain(fs *flag.FlagSet, ha bool, delay, timeout time.Duration) error {
	if delay < 0 {
		return fmt.Errorf("--drain-delay %v: must not be negative (0 = don't wait)", delay)
	}
	if timeout < 0 {
		return fmt.Errorf("--drain-timeout %v: must not be negative (0 = as long as --shutdown-timeout)", timeout)
	}
	var err error
	fs.Visit(func(f *flag.Flag) {
		if (f.Name == "drain-delay" || f.Name == "drain-timeout") && !ha {
			err = fmt.Errorf("--%s needs --ha: only a replica has others that take over", f.Name)
		}
	})
	return err
}

// stopLimit is how long a stop may take: the delay of a replica, and then what it
// waits for.
type stopLimit struct{ delay, commands time.Duration }

// stopApp stops a after the first signal. The second one ends now, which cuts
// what is left.
func stopApp(a *app.App, now context.Context, limit stopLimit) error {
	fmt.Fprintln(os.Stderr, "sp: shutting down")
	if n := waitedFor(a); n > 0 && limit.commands > 0 {
		fmt.Fprintf(os.Stderr, "sp: letting what runs finish for up to %v (requests: %d); Ctrl-C or SIGTERM again cuts it\n", limit.commands, n)
	}
	ctx, cancel := context.WithTimeout(now, limit.delay+limit.commands)
	defer cancel()
	err := a.Shutdown(ctx)
	if now.Err() != nil {
		return nil // whoever stops it knows
	}
	if errors.Is(err, context.DeadlineExceeded) {
		// It did what it was told: systemd would call the unit failed.
		fmt.Fprintf(os.Stderr, "sp: cut what had not finished after %v\n", limit.commands)
		return nil
	}
	if err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

// waitedFor is how many requests a stop of a waits for.
func waitedFor(a *app.App) int {
	switch {
	case a.Gateway == nil:
		return total(a.Node.Open())
	case a.Node == nil:
		return total(a.Gateway.Open())
	}
	return a.Gateway.UnderWay()
}

func total(open map[string]int) (n int) {
	for _, k := range open {
		n += k
	}
	return n
}
