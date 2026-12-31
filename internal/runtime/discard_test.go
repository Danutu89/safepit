package runtime

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The root disk takes discards where Firecracker knows them. An older one
// refuses a request with a field that it doesn't know, and no sandbox starts.
func TestRootDiskTakesDiscards(t *testing.T) {
	for name, c := range map[string]struct {
		version string
		want    bool
	}{
		"now":             {"Firecracker v1.19.0", true},
		"oldest that can": {"Firecracker v1.17.0", true},
		"too old":         {"Firecracker v1.16.1", false},
		"unknown version": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctl := fakeFirecracker(t)
			f.FirecrackerVersion = c.version
			if _, err := f.Create(t.Context(), Spec{ID: "sb", DiskMiB: 1}); err != nil {
				t.Fatal(err)
			}
			drives := 0
			for _, call := range ctl.takeCalls() {
				if call.Path != "/drives/rootfs" {
					continue
				}
				drives++
				var got map[string]any
				if err := json.Unmarshal([]byte(call.Body), &got); err != nil {
					t.Fatal(err)
				}
				if discard, there := got["discard"]; there != c.want || c.want && discard != true {
					t.Errorf("discard in %s, want %t", call.Body, c.want)
				}
				// Discards need this engine, also if another becomes the default.
				if engine, there := got["io_engine"]; there != c.want || c.want && engine != "Sync" {
					t.Errorf("io_engine in %s", call.Body)
				}
			}
			if drives != 1 {
				t.Errorf("%d root disks", drives)
			}
			if f.Trims() != c.want {
				t.Errorf("Trims() = %t, want %t", f.Trims(), c.want)
			}
		})
	}
}

// A template snapshot has the drive that it was made with. One from before the
// root disk took discards must not be used any more.
func TestTemplateSnapshotKeyHasTheRootDisk(t *testing.T) {
	f, _ := warmFirecracker(t, nil)
	openWarm(t, f)
	waitWarm(t, f)
	f.FirecrackerVersion = "Firecracker v1.19.0"
	spec := Spec{}
	key, err := f.warmKey(spec)
	if err != nil {
		t.Fatal(err)
	}
	// The key as it was then.
	asked := fmt.Sprintf("%q %d %d %d", templateName(spec), effectiveVCPUs(spec), effectiveMemoryMiB(spec), effectiveDiskMiB(spec))
	from := fmt.Sprintf("1 %s %q %q %q %q %t", asked, f.FirecrackerVersion, f.CPUTemplate, f.HostCPU, f.warm.kernel, f.Jailer != "")
	for _, p := range []string{f.KernelPath, filepath.Join(f.TemplatesDir, templateName(spec), "rootfs.ext4"), f.Binary} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		from += fmt.Sprintf(" %d %d %d", st.Size(), st.ModTime().UnixNano(), inode(st))
	}
	from += " " + f.bootArgs("", guestAgentPath, true)
	if old := shortHash(asked) + "-" + shortHash(from); key == old {
		t.Error("a snapshot without discards would still be used")
	} else if a, _, _ := strings.Cut(old, "-"); !strings.HasPrefix(key, a+"-") {
		t.Errorf("the new snapshot %s does not replace the old one %s", key, old)
	}
}
