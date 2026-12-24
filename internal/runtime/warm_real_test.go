//go:build linux

package runtime

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// What a sandbox tells about itself, one thing per line. The values under
// "random" must be of one sandbox alone.
const whoAmI = `
echo "random urandom $(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
echo "random uuid $(cat /proc/sys/kernel/random/uuid)"
echo "random boot_id $(cat /proc/sys/kernel/random/boot_id)"
echo "random temp $(mktemp -u)"
if command -v python3 >/dev/null; then
  echo "random getrandom $(python3 -c 'import os; print(os.getrandom(32).hex())')"
  echo "random python $(python3 -c 'import random; print(random.random())')"
fi
echo "hostname $(hostname)"
echo "id $SAFEPIT_SANDBOX_ID"
echo "mine $MINE"
echo "clock $(date +%s)"
echo "marks $(ls /root/mark-* 2>/dev/null | wc -l)"
touch "/root/mark-$SAFEPIT_SANDBOX_ID"
`

// Sandboxes restored from one template snapshot, at once and one after
// another, share no random number, id, name, environment or file.
func TestRealFirecrackerTemplateIsolation(t *testing.T) {
	f := realFirecracker(t, Options{})
	waitWarm(t, f)
	f.warm.mu.Lock()
	ready := 0
	for _, tpl := range f.warm.templates {
		if tpl.ready {
			ready++
		}
	}
	f.warm.mu.Unlock()
	if ready != 1 {
		t.Fatalf("%d template snapshots are ready, want 1", ready)
	}

	var mu sync.Mutex
	seen := map[string]string{} // random value -> where it was
	one := func(id string) {
		inst, err := f.Create(t.Context(), Spec{ID: id, Env: map[string]string{"MINE": "secret of " + id}})
		if err != nil {
			t.Errorf("%s: %v", id, err)
			return
		}
		defer f.Destroy(t.Context(), id)
		if !inst.GuestTold {
			t.Errorf("%s booted, it was not restored", id)
		}
		r, err := realFCGuest(t, f, id).Exec(t.Context(), proto.ExecRequest{Shell: whoAmI, Cwd: "/"})
		if err != nil || r.ExitCode != 0 {
			t.Errorf("%s: %v %+v", id, err, r)
			return
		}
		got := map[string]string{}
		mu.Lock()
		defer mu.Unlock()
		for line := range strings.Lines(r.Stdout) {
			name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
			if name != "random" {
				got[name] = value
				continue
			}
			kind, value, _ := strings.Cut(value, " ")
			if len(value) < 8 {
				t.Errorf("%s: no value for %s", id, kind)
			}
			if where, ok := seen[value]; ok {
				t.Errorf("%s: %s %s was already in %s", id, kind, value, where)
			}
			seen[value] = id + " " + kind
		}
		for name, want := range map[string]string{"hostname": id, "id": id, "mine": "secret of " + id, "marks": "0"} {
			if got[name] != want {
				t.Errorf("%s: %s is %q, want %q", id, name, got[name], want)
			}
		}
		if clock, err := strconv.ParseFloat(got["clock"], 64); err != nil || math.Abs(clock-float64(time.Now().Unix())) > 5 {
			t.Errorf("%s: its clock is %q", id, got["clock"])
		}
	}
	for round := range 2 {
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				one(fmt.Sprintf("iso-%d-%d", round, i))
			}()
		}
		wg.Wait()
	}
	if want := 8 * 4; len(seen) < want {
		t.Errorf("only %d random values were compared, want at least %d", len(seen), want)
	}
}
