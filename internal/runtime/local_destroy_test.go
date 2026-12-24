package runtime

import (
	"context"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// TestLocalDestroyWaitsForTheCommands: a command still being killed can write
// in the directory while it is removed, which fails with "directory not empty".
func TestLocalDestroyWaitsForTheCommands(t *testing.T) {
	for name, body := range map[string]string{
		"exec":       `{"shell":"sleep 60"}`,
		"background": `{"shell":"sleep 60","background":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			l, err := NewLocal("")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			if _, err := l.Create(t.Context(), Spec{ID: "busy"}); err != nil {
				t.Fatal(err)
			}
			in, err := l.get("busy")
			if err != nil {
				t.Fatal(err)
			}
			busy := func() int { s := in.srv.Status(); return s.InFlight + s.Background }
			hc := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return l.Dial(ctx, "busy", proto.VsockControlPort)
			}}}
			done := make(chan struct{})
			go func() {
				defer close(done)
				if r, err := hc.Post("http://guest/v1/exec", "application/json", strings.NewReader(body)); err == nil {
					r.Body.Close()
				}
			}()
			if name == "background" {
				<-done // answered: only the process is left
			}
			for end := time.Now().Add(5 * time.Second); busy() != 1; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("%d commands run, want 1", busy())
				}
			}
			if err := l.Destroy(t.Context(), "busy"); err != nil {
				t.Error(err)
			}
			if n := busy(); n != 0 {
				t.Errorf("%d commands still run after the delete", n)
			}
			if _, err := os.Stat(in.dir); !os.IsNotExist(err) {
				t.Errorf("the directory is still there: %v", err)
			}
			<-done
		})
	}
}
