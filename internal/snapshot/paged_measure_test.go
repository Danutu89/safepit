package snapshot

import (
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestMeasurePaged prints how long the reads take that a guest waits for when
// its memory comes later, on the bucket of TestMeasureRestore: opening the
// snapshot, the 48 blocks that a guest needed the last time, a fault in the
// middle of the download, and everything. It has no guest and no userfaultfd.
// SBX_MEASURE_S3=1 runs it.
func TestMeasurePaged(t *testing.T) {
	if os.Getenv("SBX_MEASURE_S3") != "1" {
		t.Skip("set SBX_MEASURE_S3=1")
	}
	dir, err := os.MkdirTemp(os.Getenv("SBX_MEASURE_DIR"), "paged-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	far := newFarS3()
	src := far.node(t, "")
	size := int64(envInt("SBX_MEASURE_MEM_MIB", 512)) << 20
	mem := filepath.Join(dir, "mem")
	fillMemory(t, mem, rand.New(rand.NewSource(1)), size, 4)
	m := newManifest()
	putFile(t, src, m, "sandboxes/sb/hibernate/", "mem", mem, BlockOptions{})
	for range envInt("SBX_MEASURE_ROUNDS", 3) {
		for _, vms := range []int{1, 2} {
			node := far.node(t, dir)
			var wg sync.WaitGroup
			for vm := range vms {
				wg.Add(1)
				go func() {
					defer wg.Done()
					from := time.Now()
					p, err := node.OpenPaged(t.Context(), m.Part("mem"))
					if err != nil {
						t.Error(err)
						return
					}
					defer p.Close()
					opened := time.Since(from)
					blocks := p.Blocks()
					hot := map[int64]bool{}
					var first []int64
					for _, i := range rand.New(rand.NewSource(7)).Perm(len(blocks))[:min(48, len(blocks))] {
						hot[blocks[i]] = true
						first = append(first, blocks[i])
					}
					var mu sync.Mutex
					var hotAt, faultTook time.Duration
					left := len(hot)
					var fault sync.WaitGroup
					err = p.ReadAll(t.Context(), first, func(int64) bool { return false }, func(i int64, _ []byte) error {
						mu.Lock()
						defer mu.Unlock()
						if hot[i] {
							delete(hot, i)
							if left--; left == 0 {
								hotAt = time.Since(from)
								fault.Add(1)
								go func() {
									defer fault.Done()
									asked := time.Now()
									if err := p.Read(t.Context(), blocks[len(blocks)-1], func([]byte) error { return nil }); err != nil {
										t.Error(err)
									}
									faultTook = time.Since(asked)
								}()
							}
						}
						return nil
					})
					if err != nil {
						t.Error(err)
					}
					all := time.Since(from)
					fault.Wait()
					t.Logf("paged, VM %d of %d: opened %5.0f ms, needed first %5.0f ms, one fault %5.0f ms, everything %5.0f ms",
						vm+1, vms, ms(opened), ms(hotAt), ms(faultTook), ms(all))
				}()
			}
			wg.Wait()
		}
	}
}
