package runtime

import (
	"encoding/json"
	"strings"
	"testing"
)

// A VM gets the balloon before it starts, where Firecracker and the operator
// allow it. A VM has none otherwise, and starts as before.
func TestGuestReportsFreeMemory(t *testing.T) {
	for name, c := range map[string]struct {
		version string
		off     bool
		want    bool
	}{
		"now":             {"Firecracker v1.19.0", false, true},
		"oldest that can": {"Firecracker v1.17.0", false, true},
		"too old":         {"Firecracker v1.16.1", false, false},
		"unknown version": {"", false, false},
		"turned off":      {"Firecracker v1.19.0", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctl := fakeFirecracker(t)
			f.FirecrackerVersion, f.NoFreePageReporting = c.version, c.off
			if _, err := f.Create(t.Context(), Spec{ID: "sb", DiskMiB: 1}); err != nil {
				t.Fatal(err)
			}
			balloon, started := "", false
			for _, call := range ctl.takeCalls() {
				switch call.Path {
				case "/actions":
					started = true
				case "/balloon":
					if started || balloon != "" {
						t.Errorf("%s %s after the start, or twice", call.Method, call.Path)
					}
					balloon = call.Body
				}
			}
			if !c.want {
				if balloon != "" {
					t.Errorf("a balloon: %s", balloon)
				}
				return
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(balloon), &got); err != nil {
				t.Fatalf("balloon %q: %v", balloon, err)
			}
			// It takes no memory from the guest, and hinting can corrupt it.
			if got["free_page_reporting"] != true || got["amount_mib"] != 0.0 || got["free_page_hinting"] != nil {
				t.Errorf("balloon %s", balloon)
			}
		})
	}
}

// A template snapshot has the devices it was made with: one without the balloon
// is not used for a VM that should have it, nor the other way around.
func TestTemplateSnapshotKeyHasTheBalloon(t *testing.T) {
	f, _ := warmFirecracker(t, nil)
	openWarm(t, f)
	waitWarm(t, f)
	f.FirecrackerVersion = "Firecracker v1.19.0"
	keys := map[bool]string{}
	for _, off := range []bool{false, true} {
		f.NoFreePageReporting = off
		key, err := f.warmKey(Spec{})
		if err != nil {
			t.Fatal(err)
		}
		keys[off] = key
	}
	if keys[false] == keys[true] {
		t.Error("the same snapshot with and without the balloon")
	}
	asked, _, _ := strings.Cut(keys[true], "-")
	if !strings.HasPrefix(keys[false], asked+"-") {
		t.Errorf("%s does not replace %s", keys[false], keys[true])
	}
}
