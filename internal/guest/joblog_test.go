//go:build unix

package guest

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// log reads a part of the log of a process.
func (x *logFixture) log(pid int, query string) (code int, part string, from, end int64) {
	x.t.Helper()
	resp, err := x.c.HTTP.Get(fmt.Sprintf("%s/v1/procs/%d/log%s", x.c.Base, pid, query))
	if err != nil {
		x.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		x.t.Fatal(err)
	}
	from, _ = strconv.ParseInt(resp.Header.Get(proto.HeaderLogOffset), 10, 64)
	end, _ = strconv.ParseInt(resp.Header.Get(proto.HeaderLogEnd), 10, 64)
	return resp.StatusCode, string(b), from, end
}

func TestLogOfAProcess(t *testing.T) {
	x := newLogFixture(t, logLimits{size: 64 << 20, keep: 32 << 20, finished: 16, grace: time.Minute})
	pid := x.start("echo one; echo two >&2; exit 3")
	x.until("it ends", func() bool { return !x.running(pid) })
	if code, part, from, end := x.log(pid, ""); code != 200 || part != "one\ntwo\n" || from != 0 || end != 8 {
		t.Fatalf("all of it: %d %q from %d of %d", code, part, from, end)
	}
	if _, part, from, end := x.log(pid, "?offset=4"); part != "two\n" || from != 4 || end != 8 {
		t.Fatalf("the rest: %q from %d of %d", part, from, end)
	}
	if code, part, from, end := x.log(pid, "?offset=900"); code != 200 || part != "" || from != 8 || end != 8 {
		t.Fatalf("after its end: %d %q from %d of %d", code, part, from, end)
	}
	if code, _, _, _ := x.log(pid, "?offset=-1"); code != http.StatusBadRequest {
		t.Fatalf("a negative offset: %d", code)
	}
	if code, _, _, _ := x.log(pid+100000, ""); code != http.StatusNotFound {
		t.Fatalf("no such process: %d", code)
	}

	big := x.start("head -c 2500000 /dev/zero")
	x.until("it ends", func() bool { return !x.running(big) })
	n := int64(0)
	for i, want := range []int{maxLogChunk, maxLogChunk, 2500000 - 2*maxLogChunk, 0} {
		_, part, from, end := x.log(big, "?offset="+strconv.FormatInt(n, 10))
		if len(part) != want || from != n || end != 2500000 {
			t.Fatalf("part %d: %d bytes from %d of %d, want %d", i, len(part), from, end, want)
		}
		n += int64(len(part))
	}
}

// Who follows a log misses nothing when its start is dropped meanwhile, and is
// told when what is missing was dropped before it was read.
func TestLogOffsetsOutliveACut(t *testing.T) {
	x := newLogFixture(t, logLimits{size: 256 << 10, keep: 128 << 10, finished: 16, grace: time.Minute})
	next := x.path(1) + ".go"
	const lines = 6000 // of 102 bytes
	pid := x.start(fmt.Sprintf(`seq -f 'line %%07.0f %s' 0 %d; until [ -e %s ]; do sleep 0.01; done; echo last`, strings.Repeat("x", 88), lines-1, next))
	x.until("the log is cut", func() bool {
		_, _, _, end := x.log(pid, "?offset=0")
		fi, err := os.Stat(x.path(pid))
		return err == nil && end == lines*102 && fi.Size() < 256<<10
	})
	_, part, from, end := x.log(pid, "?offset=0")
	rest, ok := strings.CutPrefix(part, droppedMark)
	if !ok || from == 0 || end != lines*102 || from+int64(len(part)) != end {
		t.Fatalf("%.80q from %d of %d", part, from, end)
	}
	first := from + int64(len(droppedMark))
	if want := fmt.Sprintf("line %07d ", first/102); first%102 != 0 || !strings.HasPrefix(rest, want) {
		t.Fatalf("at offset %d: %.20q, want %q", first, rest, want)
	}
	const read = (lines - 10) * 102
	if _, part, from, _ := x.log(pid, "?offset="+strconv.Itoa(read)); from != read || !strings.HasPrefix(part, fmt.Sprintf("line %07d ", lines-10)) {
		t.Fatalf("reading on: %.20q from %d", part, from)
	}
	if err := os.WriteFile(next, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	x.until("it ends", func() bool { return !x.running(pid) })
	if _, part, _, _ := x.log(pid, "?offset="+strconv.FormatInt(end, 10)); part != "last\n" {
		t.Fatalf("what came after: %q", part)
	}
}

// Only a VM has a disk of its own: elsewhere this would reach that of the host.
func TestGrowOutsideAVM(t *testing.T) {
	x := newLogFixture(t, logLimits{size: 64 << 20, keep: 32 << 20, finished: 16, grace: time.Minute})
	for bytes, want := range map[int64]int{1 << 30: http.StatusConflict, 0: http.StatusBadRequest, -1: http.StatusBadRequest} {
		var se *StatusError
		if err := x.c.Grow(t.Context(), proto.GrowRequest{DiskBytes: bytes}); !errors.As(err, &se) || se.Code != want {
			t.Errorf("%d bytes: %v, want %d", bytes, err, want)
		}
	}
}
