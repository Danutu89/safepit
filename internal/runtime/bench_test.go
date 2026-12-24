package runtime

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// How a sandbox gets its root disk: 64 MiB, of which 8 MiB were ever written,
// like a template with free space in it. "clone" is what cloneOrCopy does here:
// a reflink where the filesystem has them, else the stream copy, which reads
// and writes the holes too. "copy" is always the stream copy.
func BenchmarkRootfs(b *testing.B) {
	const size, used = 64 << 20, 8 << 20
	dir := b.TempDir()
	src, dst := filepath.Join(dir, "template"), filepath.Join(dir, "rootfs")
	if err := os.WriteFile(src, bytes.Repeat([]byte("template"), used/8), 0o600); err != nil {
		b.Fatal(err)
	}
	if err := os.Truncate(src, size); err != nil {
		b.Fatal(err)
	}
	b.Run("clone", func(b *testing.B) {
		b.SetBytes(size)
		for b.Loop() {
			if err := cloneOrCopy(src, dst); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("copy", func(b *testing.B) {
		b.SetBytes(size)
		for b.Loop() {
			in, err := os.Open(src)
			if err != nil {
				b.Fatal(err)
			}
			out, err := os.Create(dst)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := io.Copy(out, in); err != nil {
				b.Fatal(err)
			}
			in.Close()
			if err := out.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
