package e2e

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
)

// randomBox is what a sandbox must look like: its owner and the lines of its
// one file.
type randomBox struct {
	id, owner string
	lines     []string
}

const randomQuota = 4

type randomRun struct {
	apis  map[string]*api
	boxes []*randomBox
	dead  []*randomBox
	next  int
	trace []string
}

func (r *randomRun) note(format string, args ...any) {
	r.trace = append(r.trace, fmt.Sprintf(format, args...))
}

func (r *randomRun) owned(owner string) (n int) {
	for _, b := range r.boxes {
		if b.owner == owner {
			n++
		}
	}
	return n
}

func (r *randomRun) sandbox(b *randomBox) *guest.Client { return r.apis[b.owner].sandbox(b.id) }

// add appends a line that no other sandbox has.
func (r *randomRun) add(ctx context.Context, b *randomBox) error {
	r.next++
	line := fmt.Sprintf("%s-%d", b.id, r.next)
	res, err := r.sandbox(b).Exec(ctx, proto.ExecRequest{Shell: "echo " + line + " >> log; tail -n 1 log"})
	if err != nil || res.ExitCode != 0 || res.Stdout != line+"\n" {
		return fmt.Errorf("append in %s: %+v %v", b.id, res, err)
	}
	b.lines = append(b.lines, line)
	return nil
}

func (r *randomRun) read(ctx context.Context, b *randomBox) ([]string, error) {
	res, err := r.sandbox(b).Exec(ctx, proto.ExecRequest{Shell: "cat log 2>/dev/null || true"})
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", b.id, err)
	}
	return strings.Fields(res.Stdout), nil
}

// refused checks that no call wakes b, which a client just paused, and resumes it.
func (r *randomRun) refused(ctx context.Context, b *randomBox) error {
	if _, err := r.read(ctx, b); err == nil || !strings.Contains(err.Error(), "paused by a client") {
		return fmt.Errorf("a call to %s, which a client paused: %v", b.id, err)
	}
	if code := r.apis[b.owner].do("POST", "/v1/sandboxes/"+b.id+"/resume", nil, nil); code != http.StatusOK {
		return fmt.Errorf("resume %s: %d", b.id, code)
	}
	return nil
}

func (r *randomRun) check(ctx context.Context, b *randomBox) error {
	got, err := r.read(ctx, b)
	if err == nil && !slices.Equal(got, b.lines) {
		err = fmt.Errorf("%s holds %v, want %v", b.id, got, b.lines)
	}
	return err
}

// step does one random operation; the text of its error says what went wrong.
func (r *randomRun) step(ctx context.Context, rng *rand.Rand) error {
	owner := []string{"o1", "o2"}[rng.IntN(2)]
	if len(r.boxes) == 0 || rng.IntN(8) == 0 {
		full := r.owned(owner) >= randomQuota
		var sb proto.Sandbox
		code := r.apis[owner].do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb)
		r.note("create by %s: %d %s", owner, code, sb.ID)
		switch {
		case full && code == http.StatusTooManyRequests:
			return nil
		case full || code != http.StatusCreated || sb.State != proto.StateRunning:
			return fmt.Errorf("create with quota full=%v: %d %+v", full, code, sb)
		}
		r.boxes = append(r.boxes, &randomBox{id: sb.ID, owner: owner})
		return nil
	}
	i := rng.IntN(len(r.boxes))
	b := r.boxes[i]
	c, path := r.apis[b.owner], "/v1/sandboxes/"+b.id
	switch op := rng.IntN(12); op {
	case 0, 1, 2:
		r.note("append in %s", b.id)
		return r.add(ctx, b)
	case 3:
		r.note("read %s", b.id)
		return r.check(ctx, b)
	case 4, 5:
		what := []string{"pause", "resume"}[op-4]
		code := c.do("POST", path+"/"+what, nil, nil)
		r.note("%s %s: %d", what, b.id, code)
		if code != http.StatusOK {
			return fmt.Errorf("%s %s: %d", what, b.id, code)
		}
		if what == "pause" {
			return r.refused(ctx, b)
		}
	case 6, 7:
		full := r.owned(b.owner) >= randomQuota
		var sb proto.Sandbox
		code := c.do("POST", path+"/fork", nil, &sb)
		r.note("fork %s: %d %s", b.id, code, sb.ID)
		switch {
		case full && code == http.StatusTooManyRequests:
			return nil
		case full || code != http.StatusCreated:
			return fmt.Errorf("fork %s with quota full=%v: %d", b.id, full, code)
		}
		child := &randomBox{id: sb.ID, owner: b.owner, lines: slices.Clone(b.lines)}
		r.boxes = append(r.boxes, child)
		return r.check(ctx, child)
	case 8:
		code := c.do("DELETE", path, nil, nil)
		r.note("delete %s: %d", b.id, code)
		if code != http.StatusNoContent {
			return fmt.Errorf("delete %s: %d", b.id, code)
		}
		r.boxes = slices.Delete(r.boxes, i, i+1)
		r.dead = append(r.dead, b)
	case 9:
		d := time.Duration(rng.IntN(120)) * time.Millisecond
		r.note("idle for %s", d)
		time.Sleep(d)
	case 10, 11:
		return r.together(ctx, b, rng.IntN(2) == 0)
	}
	return nil
}

// together appends from several calls while the sandbox is paused, resumed and
// forked. Every line must land exactly once, and the fork must hold a part of
// the file that existed at some moment.
func (r *randomRun) together(ctx context.Context, b *randomBox, del bool) error {
	r.note("at once on %s: 4 appends, pause, resume, fork, delete=%v", b.id, del)
	c, path := r.apis[b.owner], "/v1/sandboxes/"+b.id
	full := r.owned(b.owner) >= randomQuota
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	var fresh []string
	do := func(f func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f(); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	for range 4 {
		r.next++
		line := fmt.Sprintf("%s-%d", b.id, r.next)
		do(func() error {
			res, err := r.sandbox(b).Exec(ctx, proto.ExecRequest{Shell: "echo " + line + " >> log"})
			if err != nil || res.ExitCode != 0 {
				var se *guest.StatusError
				if del && (err == nil || errors.As(err, &se)) {
					return nil // the sandbox was going away
				}
				if err != nil && strings.Contains(err.Error(), "paused by a client") {
					return nil // it came between the pause and the resume, and did not run
				}
				return fmt.Errorf("append in %s: %+v %v", b.id, res, err)
			}
			mu.Lock()
			fresh = append(fresh, line)
			mu.Unlock()
			return nil
		})
	}
	for _, what := range []string{"pause", "resume"} {
		do(func() error {
			if code := c.do("POST", path+"/"+what, nil, nil); code != http.StatusOK && !(del && code < 500) {
				return fmt.Errorf("%s %s: %d", what, b.id, code)
			}
			return nil
		})
	}
	var child proto.Sandbox
	do(func() error {
		code := c.do("POST", path+"/fork", nil, &child)
		if code != http.StatusCreated && !(full && code == http.StatusTooManyRequests) && !(del && code < 500) {
			return fmt.Errorf("fork %s: %d", b.id, code)
		}
		return nil
	})
	if del {
		do(func() error {
			if code := c.do("DELETE", path, nil, nil); code != http.StatusNoContent {
				return fmt.Errorf("delete %s: %d", b.id, code)
			}
			return nil
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if !del { // the pause may have come after the resume
		if code := c.do("POST", path+"/resume", nil, nil); code != http.StatusOK {
			return fmt.Errorf("resume %s: %d", b.id, code)
		}
	}
	all := append(slices.Clone(b.lines), fresh...)
	if child.ID != "" {
		cb := &randomBox{id: child.ID, owner: b.owner}
		got, err := r.read(ctx, cb)
		if err != nil {
			return err
		}
		if len(got) < len(b.lines) || !slices.Equal(got[:len(b.lines)], b.lines) {
			return fmt.Errorf("fork %s holds %v, its parent had %v", child.ID, got, b.lines)
		}
		if !del {
			for _, l := range got {
				if !slices.Contains(all, l) {
					return fmt.Errorf("fork %s holds %q, which its parent never had", child.ID, l)
				}
			}
		}
		cb.lines = got
		r.boxes = append(r.boxes, cb)
	}
	if del {
		r.boxes = slices.DeleteFunc(r.boxes, func(x *randomBox) bool { return x == b })
		r.dead = append(r.dead, b)
		return nil
	}
	got, err := r.read(ctx, b)
	if err != nil {
		return err
	}
	want := slices.Clone(all)
	sorted := slices.Clone(got)
	slices.Sort(want)
	slices.Sort(sorted)
	if !slices.Equal(want, sorted) || !slices.Equal(got[:len(b.lines)], b.lines) {
		return fmt.Errorf("%s holds %v, want %v then %v in any order", b.id, got, b.lines, fresh)
	}
	b.lines = got
	return nil
}

// verify checks what every owner sees, and that nothing dead answers.
func (r *randomRun) verify() error {
	for owner, c := range r.apis {
		var list []proto.Sandbox
		if code := c.do("GET", "/v1/sandboxes", nil, &list); code != http.StatusOK {
			return fmt.Errorf("list by %s: %d", owner, code)
		}
		var got, want []string
		for _, sb := range list {
			got = append(got, sb.ID)
		}
		for _, b := range r.boxes {
			if b.owner == owner {
				want = append(want, b.id)
				continue
			}
			for _, m := range [][2]string{{"GET", ""}, {"POST", "/pause"}, {"POST", "/fork"}, {"DELETE", ""}, {"GET", "/files?path=log"}} {
				if code := c.do(m[0], "/v1/sandboxes/"+b.id+m[1], nil, nil); code != http.StatusNotFound {
					return fmt.Errorf("%s got %d at %s %s of %s, which is not theirs", owner, code, m[0], m[1], b.id)
				}
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			return fmt.Errorf("%s lists %v, want %v", owner, got, want)
		}
	}
	for _, b := range r.dead {
		if code := r.apis[b.owner].do("GET", "/v1/sandboxes/"+b.id, nil, nil); code != http.StatusNotFound {
			return fmt.Errorf("deleted %s answers %d", b.id, code)
		}
	}
	return nil
}

// TestRandomSandboxes runs random operations through the whole stack with the
// local runtime: files must survive pauses, hibernation and forks, stay with
// their sandbox and their owner, and nothing may be left behind. See
// docs/TESTING.md for SAFEPIT_FUZZ_SEQ_TIME and SAFEPIT_FUZZ_SEQ_SEED.
func TestRandomSandboxes(t *testing.T) {
	run := func(seed uint64) {
		cfg := app.Config{MaxSandboxesPerOwner: randomQuota}
		if seed%2 == 0 { // sandboxes fall asleep between and during the steps
			cfg.IdleTimeout, cfg.HibernateAfter, cfg.TickInterval = 30*time.Millisecond, 30*time.Millisecond, 5*time.Millisecond
		}
		a, c := start(t, cfg)
		defer a.Close()
		r := &randomRun{apis: map[string]*api{}}
		for _, o := range []string{"o1", "o2"} {
			key, err := a.Gateway.CreateAPIKey(t.Context(), o, "test")
			if err != nil {
				t.Fatal(err)
			}
			r.apis[o] = &api{t: t, base: c.base, key: key, hc: c.hc}
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		rng := rand.New(rand.NewPCG(seed, 0))
		fail := func(err error) {
			t.Fatalf("SAFEPIT_FUZZ_SEQ_SEED=%d: %v\n  %s", seed, err, strings.Join(r.trace, "\n  "))
		}
		for range 30 {
			err := r.step(ctx, rng)
			if err == nil {
				err = r.verify()
			}
			if err != nil {
				fail(err)
			}
		}
		for _, b := range r.boxes {
			if err := r.check(ctx, b); err != nil {
				fail(err)
			}
			if code := r.apis[b.owner].do("DELETE", "/v1/sandboxes/"+b.id, nil, nil); code != http.StatusNoContent {
				fail(fmt.Errorf("delete %s at the end: %d", b.id, code))
			}
		}
		if left := a.Node.List(); len(left) != 0 {
			fail(fmt.Errorf("the node still holds %v", left))
		}
	}
	if v := os.Getenv("SAFEPIT_FUZZ_SEQ_SEED"); v != "" {
		seed, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		run(seed)
		return
	}
	begin, first, n := time.Now(), uint64(1), 0
	var d time.Duration
	if v := os.Getenv("SAFEPIT_FUZZ_SEQ_TIME"); v != "" {
		var err error
		if d, err = time.ParseDuration(v); err != nil {
			t.Fatal(err)
		}
		first = uint64(begin.UnixMilli())
	}
	for ; n < 2 || time.Since(begin) < d; n++ {
		run(first + uint64(n))
	}
	t.Logf("%d sequences, first seed %d", n, first)
}
