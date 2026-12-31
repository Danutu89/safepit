package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// A container of gVisor ends when its node stops or crashes, but not when the
// node hands over to a new process: only then can that one adopt it (Successor).
// What is on disk and in the state of runsc says which containers there are; the
// rest comes with their records (KeptContainer) and over the link (Output).

// KeptContainer is Kept for a container of gVisor.
type KeptContainer struct {
	OnFiles bool      `json:"on_files,omitempty"`
	Started time.Time `json:"started"`
	Paused  bool      `json:"paused,omitempty"`
	// A save left it standing still, over its limit: see saveRoom.
	Raised bool   `json:"raised,omitempty"`
	Score  string `json:"score,omitempty"`
}

// Movable implements Successor.
func (g *GVisor) Movable(id string) error {
	_, err := g.get(id)
	return err
}

// Keep implements Keeper: only for the process that takes over.
func (g *GVisor) Keep(id string) (*Kept, error) {
	in, err := g.get(id)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	settled := g.settled
	g.mu.Unlock()
	if !settled {
		return nil, ErrNotKept
	}
	in.saving.mu.Lock()
	defer in.saving.mu.Unlock()
	return &Kept{Container: &KeptContainer{OnFiles: in.onFiles, Started: in.started, Paused: in.saving.paused,
		Raised: in.saving.raised, Score: in.saving.score}}, nil
}

// Output implements Successor: the pipe that the container writes to.
func (g *GVisor) Output(id string) (*os.File, error) {
	in, err := g.get(id)
	if err != nil || in.pipe == nil || closed(in.output) {
		return nil, err
	}
	return copyFile(in.pipe)
}

// Adopt implements Keeper.
func (g *GVisor) Adopt(ctx context.Context, spec Spec, k *Kept) (paused bool, err error) {
	if err := checkID(spec.ID); err != nil {
		return false, fmt.Errorf("runtime/gvisor: %w", err)
	}
	if k == nil || k.Container == nil {
		return false, errors.New("runtime/gvisor: it did not run in gVisor")
	}
	if !g.waits {
		return false, errors.New("runtime/gvisor: it ended with the process that had it")
	}
	in := g.newInst(spec)
	in.onFiles = k.Container.OnFiles
	if _, err := os.Stat(filepath.Join(in.bundle, "config.json")); err != nil {
		return false, fmt.Errorf("runtime/gvisor: %w", err)
	}
	if err := g.run(ctx, in.args("state", in.id)...); err != nil {
		return false, err
	}
	in.saving.paused, in.saving.score = k.Container.Paused, k.Container.Score
	if k.Container.Raised {
		if err := g.placeForRoom(ctx, in); err != nil {
			return false, err
		}
		in.saving.raised = true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.claimed[in.id] {
		return false, fmt.Errorf("runtime/gvisor: sandbox %s already exists", in.id)
	}
	if g.claimed == nil {
		g.claimed = map[string]bool{}
	}
	if g.insts == nil {
		g.insts = map[string]*gvInst{}
	}
	g.claimed[in.id], g.insts[in.id] = true, in
	in.started = k.Container.Started
	if k.Output != nil {
		in.readOutput(k.Output)
	}
	return in.saving.paused, nil
}

// readOutput keeps the end of what the container writes, and closes in.output
// after the last of it.
func (in *gvInst) readOutput(pr *os.File) (drained chan struct{}) {
	drained = make(chan struct{})
	in.pipe, in.output = pr, drained
	go func() {
		defer pr.Close()
		if _, err := io.Copy(&in.console, pr); errors.Is(err, os.ErrClosed) {
			return // by Retire: the container goes on
		}
		close(drained)
	}()
	return drained
}

// Spare implements Keeper: there is no container without its node.
func (g *GVisor) Spare(string, *Kept, ...string) bool { return false }

// Release implements Keeper.
func (g *GVisor) Release(id string) { g.forget(id) }

// SweepLeftovers implements Keeper: Open did it, unless it had to wait for the
// containers that are adopted.
func (g *GVisor) SweepLeftovers() error {
	names, err := leftovers(g.DataDir)
	if err != nil {
		return err
	}
	for _, id := range names {
		g.mu.Lock()
		used := g.claimed[id]
		g.mu.Unlock()
		if used {
			continue
		}
		in := g.newInst(Spec{ID: id})
		// A killed node leaves its "runsc create" or "restore" running (see
		// runSandbox): the container would appear after it is deleted here.
		err := killIn("/proc", in.dir)
		if err == nil {
			err = g.discard(context.Background(), in)
		}
		if err != nil {
			return fmt.Errorf("runtime/gvisor: sandbox %s of a previous node: %w", id, err)
		}
	}
	return nil
}

// LockFile implements Successor.
func (g *GVisor) LockFile() (*os.File, error) { return copyFile(g.lock) }

// Settle implements Successor.
func (g *GVisor) Settle() { g.setSettled(true) }

// Unsettle implements Successor.
func (g *GVisor) Unsettle() { g.setSettled(false) }

func (g *GVisor) setSettled(yes bool) {
	g.mu.Lock()
	g.settled = yes
	g.mu.Unlock()
}

// Own implements Successor.
func (g *GVisor) Own() error {
	g.waits = false
	return nil
}

// Retire implements Successor.
func (g *GVisor) Retire() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.retired = true
	for _, in := range g.insts {
		if in.pipe != nil {
			in.pipe.Close() // two readers would each get a part
		}
	}
	if g.lock != nil {
		g.lock.Close()
	}
}

var (
	_ Keeper    = (*GVisor)(nil)
	_ Successor = (*GVisor)(nil)
)
