package guest

import (
	"context"
	"net/http/httptest"
	"os/exec"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// The guest agent's part of an exec, next to the least any exec can cost
// ("fork-exec": the same program from this process, with nothing in between),
// and the output of a command as it is streamed.
func BenchmarkGuest(b *testing.B) {
	s, err := New(Config{Root: b.TempDir(), StateDir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	ts := httptest.NewServer(s.ControlHandler())
	b.Cleanup(func() { s.Close(); ts.Close() })
	c := &Client{Base: ts.URL, HTTP: ts.Client()}
	ctx := context.Background()

	b.Run("fork-exec", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := exec.Command("true").Run(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ExecTrue", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if res, err := c.Exec(ctx, proto.ExecRequest{Cmd: []string{"true"}}); err != nil || res.ExitCode != 0 {
				b.Fatal(res, err)
			}
		}
	})
	b.Run("Stream4MiB", func(b *testing.B) {
		b.SetBytes(4 << 20)
		b.ReportAllocs()
		for b.Loop() {
			n := 0
			if _, err := c.ExecStream(ctx, proto.ExecRequest{Shell: "yes sandbox | head -c 4194304"}, func(e proto.ExecEvent) {
				n += len(e.Data)
			}); err != nil || n < 4<<20 {
				b.Fatal(n, err)
			}
		}
	})
}
