package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

var (
	moveLook  = time.Second      // how often the commands look
	moveQuiet = 15 * time.Second // then they say that no server does anything
	moveGone  = time.Minute      // and then they stop, once the time is over too
)

type moveFlags struct {
	fs           *flag.FlagSet
	dataDir, dsn *string
	timeout      *time.Duration
	force, check *bool
}

func newMoveFlags(name string) moveFlags {
	fs := flag.NewFlagSet("node "+name, flag.ExitOnError)
	return moveFlags{fs: fs,
		dataDir: fs.String("data-dir", defaultDataDir(), "state directory"),
		dsn:     fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)"),
		timeout: fs.Duration("timeout", 10*time.Minute, "how long to try a sandbox that is in use, or that finds no room"),
		force:   fs.Bool("force", false, "also a sandbox with commands, terminals or connections open: they are cut"),
		check:   fs.Bool("check", false, "move nothing, only say what could move"),
	}
}

func (f moveFlags) request() (proto.DrainNodeRequest, error) {
	if *f.timeout < time.Second || *f.timeout > 24*time.Hour {
		return proto.DrainNodeRequest{}, errors.New("--timeout must be between 1s and 24h")
	}
	return proto.DrainNodeRequest{TimeoutSec: int((*f.timeout + time.Second - 1) / time.Second), Force: *f.force, Check: *f.check}, nil
}

func cmdNodeDrain(args []string) error {
	f := newMoveFlags("drain")
	var labels proto.NodeLabels
	f.fs.Var(&labels, "label", "`NAME=VALUE`: empty every node with it, such as provider=hetzner, instead of one; repeat it for those with all of them")
	node, err := parseOneArg(f.fs, args)
	if err != nil {
		return err
	}
	if (node == "") == (len(labels) == 0) {
		return errors.New("usage: sp node drain <id> | --label NAME=VALUE [--timeout 10m] [--force] [--check] [--data-dir …] [--store …]")
	}
	q, err := f.request()
	if err != nil {
		return err
	}
	st, err := openCLIStore(*f.dataDir, *f.dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ask := func(q proto.DrainNodeRequest, but []string) ([]store.MoveRequest, error) {
		return gateway.AskDrain(ctx, st, node, q, but...)
	}
	what, again := "node "+sanitizeCell(node), sanitizeCell(node)
	if len(labels) > 0 {
		ids, err := nodeIDsWith(ctx, st, labels)
		if err != nil {
			return fmt.Errorf("node drain: %w", err)
		}
		ask = func(q proto.DrainNodeRequest, but []string) ([]store.MoveRequest, error) {
			return gateway.AskDrainAll(ctx, st, labels, q, but...)
		}
		what, again = "every node with "+labels.String(), "--label "+labels.String()
		fmt.Fprintf(cliOut, "%s with %s: %s\n", countNoun(len(ids), "node"), labels, sanitizeCell(strings.Join(ids, ", ")))
	} else if _, err := st.GetNode(ctx, node); errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("node drain: no node %q in this store (see `sp node ls`)", node)
	} else if err != nil {
		return err
	}

	end := time.Now().Add(*f.timeout)
	w := newMoveWatch(st, cliOut)
	for {
		// What was made here while the node was not cordoned yet comes in a later round.
		rs, err := ask(q, w.asked())
		if err != nil {
			return w.stopped(ctx, err)
		}
		if len(rs) == 0 {
			break
		}
		if err := w.wait(ctx, rs); err != nil {
			return w.stopped(ctx, err)
		}
		if q.Check {
			break
		}
		q.TimeoutSec = max(int(time.Until(end)/time.Second), 1)
	}
	left := w.left()
	switch {
	case q.Check && len(left) == 0:
		fmt.Fprintf(cliOut, "all %d sandboxes of %s could move; nothing was moved\n", len(w.last), what)
		return nil
	case q.Check:
		return fmt.Errorf("%d of the %d sandboxes of %s could not move now; nothing was moved", len(left), len(w.last), what)
	case len(left) > 0 && len(labels) > 0:
		return fmt.Errorf("%s is cordoned, but %d sandboxes stay. Run this again, or `sp node uncordon %s`", what, len(left), again)
	case len(left) > 0:
		return fmt.Errorf("node %s is not empty: %d sandboxes stay on it. It gets no new ones; run this again, or `sp node uncordon %s`", sanitizeCell(node), len(left), sanitizeCell(node))
	}
	fmt.Fprintf(cliOut, "%s is empty and gets no new sandboxes: its host can go away\nonce it is back: sp node uncordon %s\n", what, again)
	return nil
}

func cmdNodeMove(args []string) error {
	f := newMoveFlags("move")
	to := f.fs.String("to", "", "the node to move it to (default: the one with the most room)")
	id, err := parseOneArg(f.fs, args)
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("usage: sp node move <sandbox> [--to <node>] [--timeout 10m] [--force] [--check] [--data-dir …] [--store …]")
	}
	q, err := f.request()
	if err != nil {
		return err
	}
	st, err := openCLIStore(*f.dataDir, *f.dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r, err := gateway.AskMove(ctx, st, id, proto.MoveSandboxRequest{To: *to, DrainNodeRequest: q})
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("node move: no sandbox %q in this store", id)
	} else if err != nil {
		return err
	}
	w := newMoveWatch(st, cliOut)
	if err := w.wait(ctx, []store.MoveRequest{r}); err != nil {
		return w.stopped(ctx, err)
	}
	if len(w.left()) > 0 {
		return fmt.Errorf("sandbox %s stays on node %s", sanitizeCell(id), sanitizeCell(r.From))
	}
	return nil
}

// moveWatch says how the moves go that one command asked for.
type moveWatch struct {
	st   store.Store
	out  io.Writer
	last map[string]store.MoveRequest
}

func newMoveWatch(st store.Store, out io.Writer) *moveWatch {
	return &moveWatch{st: st, out: out, last: map[string]store.MoveRequest{}}
}

func (w *moveWatch) asked() (ids []string) {
	for id := range w.last {
		ids = append(ids, id)
	}
	return ids
}

func (w *moveWatch) left() (rs []store.MoveRequest) {
	for _, r := range w.last {
		if r.State != store.MoveDone && r.State != store.MoveChecked && r.State != store.MoveLost {
			rs = append(rs, r)
		}
	}
	return rs
}

// errAskedAgain: somebody else asked for the same sandbox to be moved.
var errAskedAgain = errors.New("another command asked for the same sandboxes to be moved, and goes on with them")

// wait returns once all of rs have an answer.
func (w *moveWatch) wait(ctx context.Context, rs []store.MoveRequest) error {
	until := time.Time{}
	for _, r := range rs {
		w.last[r.SandboxID] = r
		if r.Until.After(until) {
			until = r.Until
		}
	}
	changed, told := time.Now(), false
	t := time.NewTicker(moveLook)
	defer t.Stop()
	for {
		from, id := rs[0].From, ""
		if slices.ContainsFunc(rs, func(r store.MoveRequest) bool { return r.From != from }) {
			from = "" // several nodes
		}
		if len(rs) == 1 {
			from, id = "", rs[0].SandboxID
		}
		now, err := w.st.ListMoves(ctx, from, id)
		if err != nil {
			return err
		}
		waiting := 0
		for _, asked := range rs {
			i := slices.IndexFunc(now, func(r store.MoveRequest) bool { return r.SandboxID == asked.SandboxID })
			if i < 0 || !now[i].CreatedAt.Equal(asked.CreatedAt) {
				return errAskedAgain
			}
			r := now[i]
			if r.State == store.MoveWaiting {
				waiting++
			}
			if old := w.last[r.SandboxID]; old.State != r.State || old.Note != r.Note {
				w.last[r.SandboxID] = r
				w.say(r)
				changed = time.Now()
			}
		}
		if waiting == 0 {
			return nil
		}
		if idle := time.Since(changed); idle > moveQuiet {
			moving, err := w.st.ListMoving(ctx)
			if err != nil {
				return err
			}
			quiet := !slices.ContainsFunc(moving, func(sb store.Sandbox) bool { _, ok := w.last[sb.ID]; return ok }) &&
				!slices.ContainsFunc(rs, func(r store.MoveRequest) bool { return w.last[r.SandboxID].Note != "" })
			switch {
			case !quiet:
				changed = time.Now()
			case idle > moveGone && time.Now().After(until):
				return errors.New("no server took this up: is one running with this store, of a version that can move sandboxes?")
			case !told:
				told = true
				fmt.Fprintln(cliErr, "no server has taken this up yet; is one running with this store?")
			}
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (w *moveWatch) say(r store.MoveRequest) {
	id, note := sanitizeCell(r.SandboxID), sanitizeCell(r.Note)
	switch r.State {
	case store.MoveDone:
		fmt.Fprintf(w.out, "%s moved to %s\n", id, sanitizeCell(r.To))
	case store.MoveChecked:
		fmt.Fprintf(w.out, "%s could move to %s\n", id, sanitizeCell(cmp.Or(r.To, "another node")))
	case store.MoveLost:
		fmt.Fprintf(w.out, "%s is lost: %s\n", id, note)
	case store.MoveFailed:
		fmt.Fprintf(w.out, "%s stays: %s\n", id, note)
	case store.MoveWaiting:
		fmt.Fprintf(w.out, "%s waits: %s\n", id, note)
	}
}

// stopped adds to an error that ended the watch what goes on without it.
func (w *moveWatch) stopped(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	return errors.New("stopped watching; the server goes on with what was asked for")
}
