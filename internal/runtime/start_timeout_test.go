package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A guest that is still starting at the limit is an error the node can tell
// from others, not the bare "context deadline exceeded" of some call.
func TestFirecrackerStartTimeout(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	ctl.guest = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	f.BootTimeout = 50 * time.Millisecond
	_, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1})
	var slow *StartTimeoutError
	if !errors.As(err, &slow) || slow.Limit != f.BootTimeout || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("create: %v", err)
	}
	wantNoEntries(t, f.DataDir)

	// A caller that gave up is not a slow machine.
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	f.BootTimeout = 0
	if _, err := f.Create(ctx, Spec{ID: "sb1", DiskMiB: 1}); err == nil || errors.As(err, &slow) {
		t.Fatalf("create of a caller that left: %v", err)
	}
}

func TestFirecrackerHugePages(t *testing.T) {
	for _, tc := range []struct {
		version string
		mem     int
		want    string
	}{
		{"Firecracker v1.19.0", 512, "Transparent"},
		{"Firecracker v1.17.0", 512, "Transparent"},
		{"Firecracker v2.0.0-dev", 512, "Transparent"},
		{"Firecracker v1.19.0", 513, ""}, // refused unless a multiple of 2 MiB
		{"Firecracker v1.16.2", 512, ""}, // does not know the value
		{"", 512, ""},
	} {
		f, ctl := fakeFirecracker(t)
		f.FirecrackerVersion = tc.version
		if _, err := f.Create(t.Context(), Spec{ID: "sb1", MemoryMiB: tc.mem, DiskMiB: 1}); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, c := range ctl.takeCalls() {
			if c.Path != "/machine-config" {
				continue
			}
			found = true
			var got struct {
				HugePages string `json:"huge_pages"`
			}
			if err := json.Unmarshal([]byte(c.Body), &got); err != nil {
				t.Fatal(err)
			}
			if got.HugePages != tc.want || tc.want == "" && strings.Contains(c.Body, "huge_pages") {
				t.Errorf("%q with %d MiB: %s, want %q", tc.version, tc.mem, c.Body, tc.want)
			}
		}
		if !found {
			t.Error("no /machine-config")
		}
	}
}
