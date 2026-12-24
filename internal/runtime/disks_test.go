package runtime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func readyDisks(f *Firecracker) []string {
	f.warm.mu.Lock()
	defer f.warm.mu.Unlock()
	var all []string
	for _, t := range f.warm.templates {
		all = append(all, t.disks...)
	}
	slices.Sort(all)
	return all
}

// diskStart reads what the tests have on a disk of 4 GiB.
func diskStart(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b := make([]byte, 4096)
	n, err := io.ReadFull(f, b)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = nil
	}
	return b[:n], err
}

func waitDisks(t *testing.T, f *Firecracker, n int) []string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		d := readyDisks(f)
		if len(d) == n {
			return d
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d ready disks, want %d", len(d), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestReadyDiskIsUsedOnce(t *testing.T) {
	f, _ := warmFirecracker(t, nil)
	f.warm.pause = 10 * time.Millisecond
	openWarm(t, f)
	waitWarm(t, f)
	if f.warm.created == nil {
		t.Skip("this file system has reflinks: no disks are made")
	}
	before := waitDisks(t, f, maxReadyDisks)
	template, err := diskStart(filepath.Join(filepath.Dir(before[0]), "rootfs.ext4"))
	if err != nil {
		t.Fatal(err)
	}

	f.warm.mu.Lock()
	f.warm.pause = time.Hour // none is made while the test looks
	f.warm.mu.Unlock()
	var taken []string
	for _, id := range []string{"sb-one", "sb-two"} {
		if _, err := f.Create(context.Background(), Spec{ID: id}); err != nil {
			t.Fatal(err)
		}
		disk := f.layout(id).hostPath("rootfs.ext4")
		got, err := diskStart(disk)
		if err != nil || !bytes.Equal(got, template) {
			t.Errorf("%s: the disk is not the template's (%v)", id, err)
		}
		if err := os.WriteFile(disk, []byte("written by "+id), 0o600); err != nil {
			t.Fatal(err)
		}
		now := readyDisks(f)
		for _, d := range before {
			if !slices.Contains(now, d) && !slices.Contains(taken, d) {
				taken = append(taken, d)
			}
		}
		if err := f.Destroy(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	if len(taken) != 2 {
		t.Errorf("two sandboxes took %d ready disks", len(taken))
	}
	for _, d := range taken {
		if _, err := os.Stat(d); err == nil {
			t.Errorf("%s is back after a sandbox had it", d)
		}
	}
	for _, d := range readyDisks(f) {
		if got, err := diskStart(d); err != nil || !bytes.Equal(got, template) {
			t.Errorf("%s is not the template's disk (%v)", d, err)
		}
	}
}

// A fork takes a ready disk too, and has what its source wrote.
func TestForkTakesAReadyDisk(t *testing.T) {
	f, _ := warmFirecracker(t, nil)
	f.warm.pause = 10 * time.Millisecond
	openWarm(t, f)
	waitWarm(t, f)
	if f.warm.created == nil {
		t.Skip("this file system has reflinks: no disks are made")
	}
	waitDisks(t, f, maxReadyDisks)
	f.warm.mu.Lock()
	f.warm.pause = time.Hour
	f.warm.mu.Unlock()
	if _, err := f.Create(t.Context(), Spec{ID: "src"}); err != nil {
		t.Fatal(err)
	}
	src := f.layout("src").hostPath("rootfs.ext4")
	disk, err := os.OpenFile(src, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range []int64{100, 1 << 20, 3 << 30} {
		if _, err := disk.WriteAt([]byte("written by src"), off); err != nil {
			t.Fatal(err)
		}
	}
	if err := disk.Close(); err != nil {
		t.Fatal(err)
	}
	// The last one finds none and copies the whole disk.
	for left := maxReadyDisks - 2; left >= -1; left-- {
		if _, err := f.Fork(t.Context(), "src", Spec{ID: "copy"}, func() {}); err != nil {
			t.Fatal(err)
		}
		if got := len(readyDisks(f)); got != max(left, 0) {
			t.Errorf("%d ready disks after the fork, want %d", got, max(left, 0))
		}
		a, err := os.Open(src)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.Open(f.layout("copy").hostPath("rootfs.ext4"))
		if err != nil {
			t.Fatal(err)
		}
		if !sameSize(a, b) {
			t.Error("the disks have other sizes")
		}
		for _, off := range []int64{0, 1 << 20, 2 << 20, 3 << 30} {
			x, y := make([]byte, 8192), make([]byte, 8192)
			_, errA := a.ReadAt(x, off)
			_, errB := b.ReadAt(y, off)
			if errA != nil || errB != nil || !bytes.Equal(x, y) {
				t.Errorf("at %d the fork has other data than its source (%v, %v)", off, errA, errB)
			}
		}
		a.Close()
		b.Close()
		if err := f.Destroy(t.Context(), "copy"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadyDisksSurviveTheNode(t *testing.T) {
	f, _ := warmFirecracker(t, nil)
	f.warm.pause = 10 * time.Millisecond
	openWarm(t, f)
	waitWarm(t, f)
	if f.warm.created == nil {
		t.Skip("this file system has reflinks: no disks are made")
	}
	before := waitDisks(t, f, maxReadyDisks)
	f.closeWarm()
	cut := filepath.Join(filepath.Dir(before[0]), readyDiskPrefix+"cut.tmp")
	if err := os.WriteFile(cut, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The machine lost power: this one has its name but not all of its data.
	damaged := before[0]
	if err := os.Truncate(damaged, 4096); err != nil {
		t.Fatal(err)
	}
	// This one is of before the machine started: a sandbox may have had it, and
	// its new name was not on the disk yet when the power went.
	oldBoot := filepath.Join(filepath.Dir(before[1]), readyDiskPrefix+"000000000000-1-1")
	if err := os.Rename(before[1], oldBoot); err != nil {
		t.Fatal(err)
	}
	before = before[2:]

	f.warm = fcWarm{pause: time.Hour}
	openWarm(t, f)
	defer f.closeWarm()
	if got := readyDisks(f); !slices.Equal(got, before) {
		t.Errorf("the next node has %v, want %v", got, before)
	}
	if _, err := os.Stat(cut); err == nil {
		t.Error("a disk cut short is still there")
	}
	if _, err := os.Stat(damaged); err == nil {
		t.Error("a damaged disk is still there")
	}
	if _, err := os.Stat(oldBoot); err == nil {
		t.Error("a disk of before the machine started is still there")
	}
}
