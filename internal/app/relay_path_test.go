package app

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A Unix socket path has a small fixed limit, which --ha hits first because
// every replica listens on one under the data dir. The kernel only says
// "invalid argument", so the start says which limit, by how much, and what to
// change, before it makes anything in the data dir.
func TestHAWithLongDataDir(t *testing.T) {
	tmp, err := os.MkdirTemp("/tmp", "sp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmp) })
	// The longest data dir that still fits, and one byte more.
	longest := maxSocketPath - len("/replicas/r012345678901.sock")
	dirOf := func(n int) string {
		return filepath.Join(tmp, strings.Repeat("d", n-len(tmp)-1))
	}

	a, err := Start(t.Context(), Config{Role: "gateway", DataDir: dirOf(longest), Store: "sqlite", HA: true})
	if err != nil {
		t.Fatalf("the longest path that fits: %v", err)
	}
	a.Close()

	dir := dirOf(longest + 1)
	a, err = Start(t.Context(), Config{Role: "gateway", DataDir: dir, Store: "sqlite", HA: true})
	if err == nil {
		a.Close()
		t.Fatal("started with a socket path over the limit")
	}
	for _, want := range []string{"--data-dir", dir, strconv.Itoa(maxSocketPath), strconv.Itoa(maxSocketPath + 1), strconv.Itoa(longest)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not say %q", err, want)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 0 {
		t.Errorf("left in the data dir: %v", left)
	}

	// Without --ha there is no socket, so the same data dir is fine.
	a, err = Start(t.Context(), Config{Role: "gateway", DataDir: dir, Store: "sqlite"})
	if err != nil {
		t.Fatalf("without --ha: %v", err)
	}
	a.Close()
}
