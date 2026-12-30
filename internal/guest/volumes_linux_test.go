//go:build linux

package guest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestOtherDisk(t *testing.T) {
	root := unix.Mkdev(254, 0)
	for name, tc := range map[string]struct {
		disks map[string]string
		want  string
		err   string
	}{
		"second":   {map[string]string{"vda": "254:0", "vdb": "254:16", "loop0": "7:0"}, "/dev/vdb", ""},
		"swapped":  {map[string]string{"vdb": "254:0", "vda": "254:16"}, "/dev/vda", ""},
		"none":     {map[string]string{"vda": "254:0", "loop0": "7:0"}, "", errNoVolumeDisk.Error()},
		"too many": {map[string]string{"vda": "254:0", "vdb": "254:16", "vdc": "254:32"}, "", "more than two"},
		"odd":      {map[string]string{"vda": "254:0", "vdb": "x"}, "", "device"},
	} {
		t.Run(name, func(t *testing.T) {
			sys := t.TempDir()
			for d, dev := range tc.disks {
				if err := os.MkdirAll(filepath.Join(sys, d), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(sys, d, "dev"), []byte(dev+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			dev, num, err := otherDisk(sys, root)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got %q, %v; want %q", dev, err, tc.err)
				}
				return
			}
			if err != nil || dev != tc.want || num != unix.Mkdev(254, 16) {
				t.Fatalf("got %q %d, %v", dev, num, err)
			}
		})
	}
	if _, _, err := awaitVolumeDisk(t.TempDir(), 20*time.Millisecond); err == nil {
		t.Error("found a disk in nothing")
	}
}

func TestMountsIn(t *testing.T) {
	info := `22 1 254:0 / / rw,relatime - ext4 /dev/root rw
30 22 254:16 / /data rw,noatime shared:1 - ext4 /dev/vdb rw
31 22 0:5 / /dev rw - devtmpfs devtmpfs rw
40 22 254:16 /www /srv/my\040site rw - ext4 /dev/vdb rw
odd
`
	if got := mountsIn(info, unix.Mkdev(254, 16)); !slices.Equal(got, []string{"/data", "/srv/my site"}) {
		t.Fatalf("%q", got)
	}
	if got := mountsIn(info, unix.Mkdev(1, 1)); len(got) != 0 {
		t.Fatalf("%q", got)
	}
	for in, want := range map[string]string{`a\134b`: `a\b`, `a\04`: `a\04`, `\999`: `\999`, "": ""} {
		if got := unescapeMount(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestEmptyVolume(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string) {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if !emptyVolume(dir) {
		t.Error("nothing in it")
	}
	mk("lost+found")
	if !emptyVolume(dir) {
		t.Error("only what mkfs makes")
	}
	mk("a")
	if emptyVolume(dir) {
		t.Error("it has a file")
	}
}

// Outside a VM the agent touches no disk, and it never takes a path of the system.
func TestVolumeOnlyInAVM(t *testing.T) {
	s, err := New(Config{Root: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	call := func(what, body string) int {
		rec := httptest.NewRecorder()
		s.ControlHandler().ServeHTTP(rec, httptest.NewRequest("POST", "/v1/system/volume/"+what, strings.NewReader(body)))
		return rec.Code
	}
	for _, what := range []string{"mount", "unmount", "sync"} {
		if code := call(what, `{"path":"/data"}`); code != http.StatusConflict {
			t.Errorf("%s: %d", what, code)
		}
		if code := call(what, `{"path":"/etc"}`); code != http.StatusBadRequest {
			t.Errorf("%s /etc: %d", what, code)
		}
	}
}

// A node that gave up on a request may have given the volume to another VM since.
func TestVolumeRequestNobodyWaitsFor(t *testing.T) {
	s := &Server{cfg: Config{System: true}}
	for _, gone := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		if gone {
			cancel()
		}
		did := false
		h := s.handleVolume(func(string) error { did = true; return nil })
		h(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(`{"path":"/data"}`)).WithContext(ctx))
		cancel()
		if did == gone {
			t.Errorf("gone %v: did it: %v", gone, did)
		}
	}
}
