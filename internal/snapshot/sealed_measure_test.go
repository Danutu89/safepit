package snapshot

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestMeasureSealed prints what a sleep and a wake of one VM cost with a sealed
// snapshot and with a plain one, from the bucket of TestMeasureRestore. The rounds of
// the two take turns, and the medians are at the end. SBX_MEASURE_S3=1 runs it.
func TestMeasureSealed(t *testing.T) {
	if os.Getenv("SBX_MEASURE_S3") != "1" {
		t.Skip("set SBX_MEASURE_S3=1")
	}
	dir, err := os.MkdirTemp(os.Getenv("SBX_MEASURE_DIR"), "sealed-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	far := newFarS3()
	memMiB := envInt("SBX_MEASURE_MEM_MIB", 512)
	mem := filepath.Join(dir, "mem")
	fillMemory(t, mem, rand.New(rand.NewSource(1)), int64(memMiB)<<20, 4)
	steps := []string{"first sleep", "sleep after 5% changed", "wake, all of the memory", "wake, one block"}
	took := map[string][]time.Duration{}
	sent := map[string]int64{}
	for round := range envInt("SBX_MEASURE_ROUNDS", 5) {
		for _, kind := range []string{"plain", "sealed"} {
			space := fmt.Sprintf("sandboxes/%s%d/", kind, round)
			prefix := space + "hibernate/"
			step := func(i int, run func()) {
				from, before := time.Now(), far.sent.Load()
				run()
				k := kind + ": " + steps[i]
				took[k] = append(took[k], time.Since(from))
				sent[k] = far.sent.Load() - before
			}
			view := func(node *S3) SnapshotStore {
				if kind == "plain" {
					return node
				}
				return sealed(t, node, 1, space)
			}
			save := func() {
				st := view(far.node(t, ""))
				if v, ok := st.(*Sealed); ok {
					st = v.New()
				}
				m := newManifest()
				putFile(t, st, m, prefix, "mem", mem, BlockOptions{})
				if err := PutManifest(t.Context(), st, prefix, m); err != nil {
					t.Fatal(err)
				}
			}
			open := func(node *S3) (SnapshotStore, string) {
				st := view(node)
				m, err := GetManifest(t.Context(), st, prefix)
				if err != nil {
					t.Fatal(err)
				}
				if v, ok := st.(*Sealed); ok {
					if st, err = v.Of(m); err != nil {
						t.Fatal(err)
					}
				}
				return st, m.Part("mem")
			}
			step(0, save)
			fh, err := os.OpenFile(mem, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < memMiB; i += 20 {
				if _, err := fh.WriteAt(blockData(int64(round*10000+len(kind)*1000+i+1), 64<<10), int64(i)<<20); err != nil {
					t.Fatal(err)
				}
			}
			fh.Close()
			step(1, save)
			node := far.node(t, filepath.Join(dir, "cache"))
			step(2, func() {
				st, key := open(node)
				if _, err := st.(LocalPather).LocalPath(key); err != nil {
					t.Fatal(err)
				}
			})
			if round == 0 && !sameContent(t, mem, node.cachePath(prefix+"mem.blocks")) {
				t.Fatal("the restored memory differs")
			}
			os.RemoveAll(node.Config.CacheDir)
			step(3, func() {
				st, key := open(far.node(t, ""))
				p, err := st.(PagedOpener).OpenPaged(t.Context(), key)
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close()
				if err := p.Read(t.Context(), p.Blocks()[3], func([]byte) error { return nil }); err != nil {
					t.Fatal(err)
				}
			})
			far.mu.Lock()
			clear(far.objects)
			far.mu.Unlock()
		}
	}
	for _, s := range steps {
		for _, kind := range []string{"plain", "sealed"} {
			d := took[kind+": "+s]
			slices.Sort(d)
			t.Logf("%-26s %-7s %7.0f ms (%.0f to %.0f), %6.1f MiB sent", s, kind, ms(d[len(d)/2]), ms(d[0]), ms(d[len(d)-1]),
				float64(sent[kind+": "+s])/(1<<20))
		}
	}
}
