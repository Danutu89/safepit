package guest

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/authbundle"
)

const guestRootVar = "SAFEPIT_TEST_GUEST_ROOT"

// TestGuestProcess is not a test: it is the guest of the one below, in a
// process of its own.
func TestGuestProcess(t *testing.T) {
	root := os.Getenv(guestRootVar)
	if root == "" {
		t.Skip("run by TestAuthSessionIsNotLeftInMemory")
	}
	s, err := New(Config{Root: root, StateDir: t.TempDir(), Env: map[string]string{"HOME": root}})
	ok(t, err)
	defer s.Close()
	ts := httptest.NewServer(s.ControlHandler())
	defer ts.Close()
	fmt.Println("guest at", ts.URL)
	io.Copy(io.Discard, os.Stdin)
}

// A snapshot has the whole memory of the guest: once a session is wiped, no
// copy of it may be left in what the guest used to receive, read and send it.
func TestAuthSessionIsNotLeftInMemory(t *testing.T) {
	t.Setenv(guestRootVar, t.TempDir())
	cmd := exec.Command(os.Args[0], "-test.run=^TestGuestProcess$", "-test.v")
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	ok(t, err)
	out, err := cmd.StdoutPipe()
	ok(t, err)
	ok(t, cmd.Start())
	defer func() { in.Close(); cmd.Wait() }()
	c := &Client{}
	for sc := bufio.NewScanner(out); c.Base == "" && sc.Scan(); {
		_, c.Base, _ = strings.Cut(sc.Text(), "guest at ")
	}
	if c.Base == "" {
		t.Fatal("the guest did not start")
	}

	ctx := t.Context()
	const control, marker = "CONTROL-of-the-search-itself", "MARKER-of-a-session-that-must-go"
	ok(t, c.SetEnv(ctx, map[string]string{"X": control}))
	if inMemory(t, cmd.Process.Pid, control) == 0 {
		t.Fatal("the search does not find what is there")
	}
	// Small ones fit in the buffers of net/http, big ones go past them.
	for _, size := range []int{100, 3000, 5000, 60000} {
		data := `{"t":"` + strings.Repeat(marker+" ", size/len(marker)+1) + `"}`
		ok(t, c.PutAuth(ctx, bundle("codex", "auth.json", data, time.Now())))
		b, err := c.GetAuth(ctx, "codex")
		ok(t, err)
		if string(b.Files["auth.json"].Data) != data {
			t.Fatalf("%d bytes: the session came back different", size)
		}
		// Refused ones pass through the guest too.
		if c.PutAuth(ctx, bundle("codex", "auth.json", data[:len(data)-1], time.Now())) == nil {
			t.Error("half a file passed")
		}
		if c.PutAuth(ctx, bundle("codex", "other.json", data, time.Now())) == nil {
			t.Error("a file codex does not have passed")
		}
		ok(t, c.DeleteAuth(ctx, "codex"))
		if n := inMemory(t, cmd.Process.Pid, marker); n != 0 {
			t.Errorf("%d bytes: %d copies left in the memory of the guest", size, n)
		}
	}
	big := bundle("codex", "auth.json", `"`+strings.Repeat(marker, 20*authbundle.MaxFile/len(marker))+`"`, time.Now())
	if c.PutAuth(ctx, big) == nil {
		t.Error("a file over the limit passed")
	}
	if n := inMemory(t, cmd.Process.Pid, marker); n != 0 {
		t.Errorf("over the limit: %d copies left in the memory of the guest", n)
	}
}

// inMemory counts text, as it is and in base64, in the memory of a process.
func inMemory(t *testing.T, pid int, text string) (n int) {
	t.Helper()
	find := [][]byte{[]byte(text)}
	for i := range 3 {
		part := text[i:]
		find = append(find, []byte(base64.StdEncoding.EncodeToString([]byte(part[:len(part)/3*3]))))
	}
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	ok(t, err)
	mem, err := os.Open(fmt.Sprintf("/proc/%d/mem", pid))
	ok(t, err)
	defer mem.Close()
	const step, over = 4 << 20, 4 << 10
	buf := make([]byte, step+over)
	for line := range strings.Lines(string(maps)) {
		var first, last uint64 // x86-64 has the vsyscall page at the very top
		var perm string
		if _, err := fmt.Sscanf(line, "%x-%x %s", &first, &last, &perm); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(perm, "rw") {
			continue
		}
		from, to := int64(first), int64(last)
		for at := from; at < to; at += step {
			got, _ := mem.ReadAt(buf[:min(int64(len(buf)), to-at)], at)
			for _, f := range find {
				n += bytes.Count(buf[:got], f)
			}
		}
	}
	return n
}
