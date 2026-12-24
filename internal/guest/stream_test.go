package guest

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// A multi-byte character split between two writes must reach the client
// intact, not as two replacement characters.
func TestStreamKeepsSplitUTF8(t *testing.T) {
	_, c := newTestGuest(t)
	var out, errOut strings.Builder
	_, err := c.ExecStream(context.Background(), proto.ExecRequest{
		Shell: `printf 'caf\303'; sleep 0.1; printf '\251 \342\202'; sleep 0.1; printf '\254\n'; printf 'x\377y\303' >&2`,
	}, func(ev proto.ExecEvent) {
		switch ev.Type {
		case "stdout":
			out.WriteString(ev.Data)
		case "stderr":
			errOut.WriteString(ev.Data)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != "café €\n" {
		t.Errorf("stdout = %q, want %q", out.String(), "café €\n")
	}
	// Bytes that never form a character are still delivered, replaced.
	if errOut.String() != "x\ufffdy\ufffd" {
		t.Errorf("stderr = %q", errOut.String())
	}
}

// Overwriting an executable script without ?mode= must not drop its x bit.
func TestWriteFileKeepsExistingMode(t *testing.T) {
	s, c := newTestGuest(t)
	p := filepath.Join(s.cfg.Root, "run.sh")
	if err := os.WriteFile(p, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteFile(context.Background(), "/run.sh", []byte("new")); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o755 {
		t.Errorf("mode = %o, want 755 kept", st.Mode().Perm())
	}
}

// Files in /proc report size 0 but have content.
func TestReadFileWithoutSize(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc")
	}
	s, c := newTestGuest(t)
	s.cfg.Root = "/"
	b, err := c.ReadFile(context.Background(), "/proc/version")
	if err != nil {
		t.Fatal(err)
	}
	if len(b) == 0 {
		t.Error("/proc/version read as empty")
	}
}
