package main

import (
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestNodeListShowsWhatIsFree(t *testing.T) {
	dir := t.TempDir()
	st, err := openCLIStore(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	const has = `{"memory_mib":16384,"cpus":8,"disk_mib":102400,"disk_free_mib":53760,"keep_memory_mib":1024,"keep_disk_mib":2560,"memory_overcommit":1,"cpu_overcommit":4}`
	for _, n := range []store.Node{
		{ID: "new", Capacity: 50, Features: proto.NodeFeatureResources, Resources: has},
		{ID: "loose", Features: proto.NodeFeatureResources, Resources: `{"memory_mib":16384,"cpus":8}`},
		{ID: "old", Resources: has}, // what a newer version of it left
	} {
		n.State, n.Runtime, n.LastHeartbeat = "ready", "local", time.Now()
		if err := st.UpsertNode(t.Context(), n); err != nil {
			t.Fatal(err)
		}
	}
	for id, state := range map[string]string{"s1": "running", "s2": "paused", "s3": "hibernated"} {
		if err := st.CreateSandbox(t.Context(), store.Sandbox{ID: id, OwnerID: "o", TemplateID: "base", NodeID: "new", State: state, VCPUs: 2, MemoryMiB: 2560}); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	out, _, err := runCLI(t, "", func() error { return cmdNode([]string{"ls", "--data-dir", dir}) })
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"new": "3/50 10.0 GiB 28 50.0 GiB", "loose": "0 any any -", "old": "0 - - -"} {
		found := false
		for line := range strings.Lines(out) {
			if f := strings.Fields(line); f[0] == id {
				found = strings.HasSuffix(strings.Join(f, " "), " - "+want) // after OWNER
			}
		}
		if !found {
			t.Errorf("%s: want %q at the end of its line in\n%s", id, want, out)
		}
	}
}
