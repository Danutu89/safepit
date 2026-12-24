package snapshot

import (
	"bytes"
	"context"
	"fmt"
	"testing"
)

// The disk store's part of a snapshot (Put, one blob for each part, with the
// whole of the sandbox's memory and disk in it) and of a destroy or a fork
// (List, for the blobs of one sandbox among those of all the others).
func BenchmarkDisk(b *testing.B) {
	ctx := context.Background()
	open := func(b *testing.B) *Disk {
		d, err := NewDisk(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		return d
	}
	b.Run("Put16MiB", func(b *testing.B) {
		d, data := open(b), bytes.Repeat([]byte("sandbox "), 2<<20)
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := d.Put(ctx, "sb1/mem", bytes.NewReader(data)); err != nil {
				b.Fatal(err)
			}
		}
	})
	for _, others := range []int{10, 1000} {
		b.Run(fmt.Sprintf("ListOneOf%d", others), func(b *testing.B) {
			d := open(b)
			for i := range others {
				if _, err := d.Put(ctx, fmt.Sprintf("sb%d/hib/manifest.json", i), bytes.NewReader([]byte("{}"))); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				if in, err := d.List(ctx, "sb7/"); err != nil || len(in) != 1 {
					b.Fatal(len(in), err)
				}
			}
		})
	}
}
