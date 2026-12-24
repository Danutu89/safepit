//go:build linux

package runtime

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/transport"
)

// realPTY runs req in a terminal and returns what it printed.
func realPTY(t *testing.T, g *GVisor, id string, req proto.PTYStartRequest) string {
	t.Helper()
	rt := transport.RoundTripper(func(ctx context.Context) (net.Conn, error) { return g.Dial(ctx, id, 10000) })
	conn, err := ptywire.Dial(t.Context(), rt, "http://guest/v1/pty", nil, ptywire.Protocol)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer time.AfterFunc(20*time.Second, func() { conn.Close() }).Stop()
	f, err := ptywire.StartFrame(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := ptywire.Write(conn, f); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for {
		f, err := ptywire.Read(conn)
		if err != nil {
			t.Fatalf("after %q: %v", out.String(), err)
		}
		if f.Type != ptywire.Stdout {
			if code, err := f.Code(); err != nil || code != 0 {
				t.Fatalf("ended with %d %q after %q", f.Type, f.Data, out.String())
			}
			return out.String()
		}
		out.Write(f.Data)
	}
}

// TestRealGVisorUser: a command and a terminal of another user are theirs, and
// cannot do what root can.
func TestRealGVisorUser(t *testing.T) {
	g := realGVisor(t)
	if _, err := g.Create(t.Context(), Spec{ID: "gvuser", MemoryMiB: 256, DiskMiB: 100}); err != nil {
		t.Fatal(err)
	}
	c := realGuest(t, g, "gvuser")
	if r := realShell(t, c, "useradd -m -s /bin/bash dev && usermod -aG audio dev && echo secret > /root/s && chmod 600 /root/s"); r.ExitCode != 0 {
		t.Fatalf("%+v", r)
	}
	check := func(id string, c *guest.Client) {
		t.Helper()
		r, err := c.Exec(t.Context(), proto.ExecRequest{User: "dev", Shell: `id -un; id -nG; echo "$HOME $PWD"; touch f && stat -c %U f; cat /root/s; echo no > /etc/x; grep CapEff /proc/self/status`})
		if err != nil {
			t.Fatal(err)
		}
		if want := "dev\ndev audio\n/home/dev /home/dev\ndev\nCapEff:\t0000000000000000\n"; r.Stdout != want || strings.Count(r.Stderr, "ermission denied") != 2 {
			t.Errorf("%s: exec: %q %q, want %q and two refusals", id, r.Stdout, r.Stderr, want)
		}
		got := realPTY(t, g, id, proto.PTYStartRequest{User: "dev",
			Shell: `id -un; pwd; stat -c %U "$(tty)"; echo named > "$(tty)"; echo controlling > /dev/tty`})
		if want := "dev\r\n/home/dev\r\ndev\r\nnamed\r\ncontrolling\r\n"; got != want {
			t.Errorf("%s: terminal: %q, want %q", id, got, want)
		}
	}
	check("gvuser", c)
	if _, err := c.Exec(t.Context(), proto.ExecRequest{User: "nobody-here", Shell: "id"}); err == nil {
		t.Error("an unknown user was accepted")
	}

	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m, err := g.Snapshot(t.Context(), "gvuser", store, "s/")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Restore(t.Context(), Spec{ID: "gvuser2", MemoryMiB: 256, DiskMiB: 100}, store, m); err != nil {
		t.Fatal(err)
	}
	check("gvuser2", realGuest(t, g, "gvuser2"))
}
