package runtime

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// tree lists what is under root: type, permissions, content or target.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			to, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = "link " + to
		case info.IsDir():
			out[rel] = "dir " + info.Mode().Perm().String()
		case info.Mode().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = fmt.Sprintf("file %v %x", info.Mode().Perm(), b)
		default:
			out[rel] = info.Mode().String()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func tarOf(t testing.TB, hdrs ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range hdrs {
		if h.Typeflag == tar.TypeReg {
			h.Size = 5
		}
		h.Mode |= 0o600
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			io.WriteString(tw, "owned")
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// FuzzReadTar unpacks any bytes: nothing outside the directory is made,
// changed or followed, nothing larger than the archive comes out of it, and
// only files, directories and symlinks do.
func FuzzReadTar(f *testing.F) {
	reg := func(n string) tar.Header { return tar.Header{Name: n, Typeflag: tar.TypeReg} }
	dir := func(n string) tar.Header { return tar.Header{Name: n, Typeflag: tar.TypeDir} }
	link := func(n, to string) tar.Header { return tar.Header{Name: n, Linkname: to, Typeflag: tar.TypeSymlink} }
	f.Add(tarOf(f, dir("d"), reg("d/f"), link("l", "d/f"), reg("g")))
	f.Add(tarOf(f, link("a", ".."), reg("a/canary")))
	f.Add(tarOf(f, link("a", "../canary"), reg("a")))
	f.Add(tarOf(f, link("a", "../canary"), dir("a")))
	f.Add(tarOf(f, link("a", ".."), link("b", "a"), dir("b/x")))
	f.Add(tarOf(f, reg("../canary")))
	f.Add(tarOf(f, reg("/canary")))
	f.Add(tarOf(f, tar.Header{Name: "h", Linkname: "../canary", Typeflag: tar.TypeLink}, reg("h")))
	f.Add(tarOf(f, tar.Header{Name: "p", Typeflag: tar.TypeFifo}, reg("p")))
	f.Add(tarOf(f, reg("f"), dir("f")))
	f.Add(tarOf(f, dir("f"), reg("f")))
	sparse := tarOf(f, reg("s"))
	// The old GNU form of a file that is all hole: 8 MiB in one block.
	copy(sparse[257:], "ustar  \x00")
	sparse[156] = 'S'
	copy(sparse[124:], "00000000000\x00") // stored size
	copy(sparse[386:], "00040000000\x0000000000000\x00")
	copy(sparse[483:], "00040000000\x00")
	sum := 0
	copy(sparse[148:], "        ")
	for _, c := range sparse[:512] {
		sum += int(c)
	}
	copy(sparse[148:], fmt.Sprintf("%06o\x00 ", sum))
	f.Add(append(sparse[:512:512], make([]byte, 1024)...))
	// And the newer one, which has the type of an ordinary file. The writer
	// leaves these records out, so they get their name afterwards.
	f.Add(bytes.ReplaceAll(tarOf(f, tar.Header{Name: "s", Typeflag: tar.TypeReg, PAXRecords: map[string]string{
		"GNU_sparse.major": "0", "GNU_sparse.minor": "1", "GNU_sparse.name": "s",
		"GNU_sparse.size": "8388608", "GNU_sparse.numblocks": "1", "GNU_sparse.map": "0,5",
	}}), []byte("GNU_sparse"), []byte("GNU.sparse")))
	f.Fuzz(func(t *testing.T, b []byte) {
		out := t.TempDir()
		canary := filepath.Join(out, "canary")
		if err := os.WriteFile(canary, []byte("mine"), 0o640); err != nil {
			t.Fatal(err)
		}
		before := tree(t, out)
		root := filepath.Join(out, "root")
		err := readTar(bytes.NewReader(b), root)
		size := int64(0)
		filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				t.Fatal(err)
			}
			switch m := info.Mode(); {
			case m.IsRegular():
				size += info.Size()
				if m.Perm()&^0o777 != 0 || m&(os.ModeSetuid|os.ModeSetgid) != 0 {
					t.Fatalf("%s has mode %v", p, m)
				}
			case !m.IsDir() && m&os.ModeSymlink == 0:
				t.Fatalf("%s is %v", p, m)
			}
			return nil
		})
		if size > int64(len(b)) {
			t.Fatalf("%d bytes of files from an archive of %d", size, len(b))
		}
		after := tree(t, out)
		for k, v := range after {
			if k == "root" || strings.HasPrefix(k, "root"+string(filepath.Separator)) {
				continue
			}
			if before[k] != v {
				t.Fatalf("%s outside the directory: %q, was %q", k, v, before[k])
			}
		}
		if len(before) != 1 || after["canary"] != before["canary"] {
			t.Fatalf("the file outside is now %q", after["canary"])
		}
		if err != nil {
			return
		}
		for tr := tar.NewReader(bytes.NewReader(b)); ; {
			hdr, err := tr.Next()
			if err != nil {
				break
			}
			if _, err := os.Lstat(filepath.Join(root, hdr.Name)); err != nil {
				t.Fatalf("accepted without its entry %q of type %q: %v", hdr.Name, hdr.Typeflag, err)
			}
		}
		// What was accepted is packed and unpacked again without a change.
		again(t, root)
	})
}

func again(t *testing.T, root string) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := writeTar(&buf, root); err != nil {
		t.Fatalf("pack: %v", err)
	}
	whole := bytes.Clone(buf.Bytes())
	dst := filepath.Join(t.TempDir(), "again")
	if err := readTar(&buf, dst); err != nil {
		t.Fatalf("unpack: %v", err)
	}
	want, got := tree(t, root), tree(t, dst)
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%q is %.200q, was %.200q", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("%d entries, were %d", len(got), len(want))
	}
	return whole
}

// FuzzTarRoundTrip packs a tree made from the input: names with any bytes the
// disk takes come back the same, and an archive that is cut is an error
// wherever the cut is.
func FuzzTarRoundTrip(f *testing.F) {
	f.Add("d a/b\nf a/b/c hello\nl a/l b/c\nf .hidden \nd ...", uint32(100))
	f.Add("f "+strings.Repeat("n", 200)+" long\nf \xff\xfe broken\nl é ../../etc/passwd\nf a\\b x", uint32(512))
	f.Add("d "+strings.Repeat("deep/", 40)+"\nf PaxHeaders.0 x\nf ././@LongLink y", uint32(1024))
	f.Add("f empty ", uint32(512))
	f.Fuzz(func(t *testing.T, script string, cut uint32) {
		if len(script) > 4096 {
			return
		}
		src := t.TempDir()
		root, err := os.OpenRoot(src)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		for i, line := range strings.Split(script, "\n") {
			op, rest, _ := strings.Cut(line, " ")
			name, body, _ := strings.Cut(rest, " ")
			// What the disk refuses is not there to pack.
			switch op {
			case "d":
				_ = mkdirAllIn(root, filepath.Clean(name), 0o755)
			case "f":
				if f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600|os.FileMode(i)&0o177); err == nil {
					f.Write(bytes.Repeat([]byte(body), 1+i*40))
					f.Close()
				}
			case "l":
				if dir, err := root.OpenRoot(filepath.Dir(name)); err == nil {
					dir.Close()
					if filepath.IsLocal(name) {
						_ = os.Symlink(body, filepath.Join(src, name))
					}
				}
			}
		}
		b := again(t, src)
		at := int(cut) % len(b)
		if err := readTar(bytes.NewReader(b[:at]), filepath.Join(t.TempDir(), "cut")); err == nil {
			t.Fatalf("an archive of %d bytes cut at %d was accepted", len(b), at)
		} else if errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	})
}

var firecrackerTemplates = regexp.MustCompile(`^(GenuineIntel/6/(85/[47]|106/6)|AuthenticAMD/25/1/1)$`)

// FuzzCPUTemplate: a template only for the CPU models Firecracker made it for,
// read from the first processor alone, and one line that tells models apart.
func FuzzCPUTemplate(f *testing.F) {
	block := func(vendor string, family, model, stepping int) string {
		return fmt.Sprintf("processor\t: 0\nvendor_id\t: %s\ncpu family\t: %d\nmodel\t\t: %d\nmodel name\t: X: 6 85 7\nstepping\t: %d\n", vendor, family, model, stepping)
	}
	f.Add(block("GenuineIntel", 6, 85, 7)+"\n"+block("GenuineIntel", 6, 85, 4), false)
	f.Add(block("GenuineIntel", 6, 143, 8)+"\n"+block("GenuineIntel", 6, 85, 7), false)
	f.Add("\n\n"+block("AuthenticAMD", 25, 1, 1), false)
	f.Add("processor\t: 0\nBogoMIPS\t: 48.00\nCPU implementer\t: 0x61\nCPU part\t: 0x000\nCPU variant\t: 0x0\nCPU revision\t: 0\n", true)
	f.Add("", false)
	f.Add("model: 1\r\nmodel:", true)
	f.Fuzz(func(t *testing.T, info string, arm bool) {
		arch, keys := "amd64", []string{"vendor_id", "cpu family", "model", "stepping"}
		if arm {
			arch, keys = "arm64", []string{"CPU implementer", "CPU part", "CPU variant", "CPU revision"}
		}
		template, name := cpuTemplate(arch, info)
		if strings.Contains(name, "\n") || name == "" {
			t.Fatalf("name %q", name)
		}
		// The first run of lines that have a colon, last value wins.
		first := regexp.MustCompile(`(?:[^\n]*:[^\n]*(?:\n|$))+`).FindString(info)
		var got []string
		for _, k := range keys {
			v := ""
			for _, l := range strings.Split(first, "\n") {
				if a, b, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(a) == k {
					v = strings.TrimSpace(b)
				}
			}
			if v == "" {
				v = "unknown"
			}
			got = append(got, v)
		}
		if made := !arm && firecrackerTemplates.MatchString(strings.Join(got, "/")); made != (template != "") {
			t.Fatalf("template %q for %q", template, got)
		}
		if template == "" && name != arch+"-"+strings.Join(got, "-") || template != "" && name != template {
			t.Fatalf("name %q for %q (template %q)", name, got, template)
		}
	})
}
