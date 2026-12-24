package runtime

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// swapVMM is a VMM that knows whether a part of it is in swap.
type swapVMM struct {
	Process
	inSwap bool
}

func (v swapVMM) swapped() bool { return v.inSwap }

// A Diff snapshot has only what the VMM has in memory. It may stand for the
// whole memory only when every page that is missing from it is zero.
func TestSnapshotOfWhatIsInMemory(t *testing.T) {
	for name, c := range map[string]struct {
		version string
		inSwap  bool
		mapped  bool // from a file, by the VMM
		want    []string
		noSync  bool // the request says not to sync
	}{
		"booted":                    {version: "Firecracker v1.19.0", want: []string{"Diff"}, noSync: true},
		"oldest that can":           {version: "Firecracker v1.16.0", want: []string{"Diff"}},
		"too old":                   {version: "Firecracker v1.15.1", want: []string{"Full"}},
		"unknown version":           {want: []string{"Full"}},
		"in swap":                   {version: "Firecracker v1.19.0", inSwap: true, want: []string{"Diff", "Full"}, noSync: true},
		"memory mapped from a file": {version: "Firecracker v1.19.0", mapped: true, want: []string{"Full"}, noSync: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctl := fakeFirecracker(t)
			f.FirecrackerVersion = c.version
			start := f.StartVMM
			f.StartVMM = func(ctx context.Context, apiSock, dir string, args []string) (Process, error) {
				p, err := start(ctx, apiSock, dir, args)
				if err != nil {
					return nil, err
				}
				return swapVMM{p, c.inSwap}, nil
			}
			store, err := snapshot.NewDisk(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			id := "src"
			if _, err := f.Create(t.Context(), Spec{ID: id, DiskMiB: 1}); err != nil {
				t.Fatal(err)
			}
			if c.mapped {
				m, err := f.Snapshot(t.Context(), id, store, "first/")
				if err != nil {
					t.Fatal(err)
				}
				id = "restored"
				if _, err := f.Restore(t.Context(), Spec{ID: id, DiskMiB: 1}, store, m); err != nil {
					t.Fatal(err)
				}
			}
			ctl.takeCalls()
			if _, err := f.Snapshot(t.Context(), id, store, "second/"); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, call := range ctl.takeCalls() {
				if call.Path != "/snapshot/create" {
					continue
				}
				var req fcSnapshotCreate
				if err := json.Unmarshal([]byte(call.Body), &req); err != nil {
					t.Fatal(err)
				}
				got = append(got, req.SnapshotType)
				// A version before 1.17 refuses a request with this field.
				if noSync := req.Sync != nil && !*req.Sync; noSync != c.noSync || req.Sync != nil && *req.Sync {
					t.Errorf("%s: sync_snapshot_files in %s", req.SnapshotType, call.Body)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("snapshots %v, want %v", got, c.want)
			}
		})
	}
}

func TestSwapInSmaps(t *testing.T) {
	const head = "aaaa0000-ffff0000 ---p 00000000 00:00 0 [rollup]\nRss:  5120 kB\n"
	for in, want := range map[string]int{
		head + "Swap:                  0 kB\nSwapPss:               7 kB\n": 0,
		head + "Swap:                 12 kB\nSwapPss:               7 kB\n": 12,
		head + "SwapPss:               7 kB\n":                              -1, // a kernel without swap accounting
		"":                                                                  -1,
	} {
		if got := swapInSmaps(in); got != want {
			t.Errorf("%q: %d, want %d", in, got, want)
		}
	}
}
