package oci

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var plenty = Limits{Bytes: 1 << 30, Files: 1000}

func noAsk() error { return nil }

func unpackIn(t *testing.T, ctx context.Context, b []byte, l Limits, room func() error) (dir string, tr *Tree, u Usage, err error) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "tree")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if tr, err = NewTree(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	u, err = tr.Unpack(ctx, bytes.NewReader(b), l, room)
	return dir, tr, u, err
}

func TestUnpack(t *testing.T) {
	setuid := file("usr/bin/su", "su")
	setuid.Mode = 0o4755
	device := entry{tar.Header{Name: "dev/null", Typeflag: tar.TypeChar, Mode: 0o666}, ""}
	b := layer(t, dir("./"), dir("usr/"), dir("usr/bin/"), dir("usr/sbin/"), link("sbin", "usr/sbin"), link("bin", "/usr/bin"),
		file("sbin/guest-agent", "agent"), file("./bin/ls", "ls"), setuid, hard("usr/bin/su2", "usr/bin/su"), device,
		file("etc/hosts", "old"), file("etc/hosts", "new"), file("usr/.wh.ls", "kept"), link("agent", "sbin/guest-agent"), link("loop", "loop"))
	for name, b := range map[string][]byte{"tar": b, "tar.gz": zipped(t, b)} {
		t.Run(name, func(t *testing.T) {
			dir, tr, used, err := unpackIn(t, t.Context(), b, plenty, noAsk)
			if err != nil {
				t.Fatal(err)
			}
			if used.Files != 15 || used.Bytes < 15*4096 {
				t.Errorf("used: %+v", used)
			}
			for name, want := range map[string]string{"usr/sbin/guest-agent": "agent", "usr/bin/ls": "ls", "etc/hosts": "new", "usr/.wh.ls": "kept", "usr/bin/su2": "su"} {
				if got, err := os.ReadFile(filepath.Join(dir, name)); string(got) != want {
					t.Errorf("%s: %q, %v", name, got, err)
				}
			}
			if st, err := os.Stat(filepath.Join(dir, "usr/bin/su")); err != nil || st.Mode()&os.ModeSetuid == 0 {
				t.Errorf("setuid: %v, %v", st, err)
			}
			if _, err := os.Lstat(filepath.Join(dir, "dev/null")); err == nil {
				t.Error("a device was made")
			}
			for _, p := range []string{"/sbin/guest-agent", "agent"} {
				fh, err := tr.Open(p)
				if err != nil {
					t.Fatalf("%s: %v", p, err)
				}
				if got, _ := io.ReadAll(fh); string(got) != "agent" {
					t.Errorf("%s: %q", p, got)
				}
				fh.Close()
			}
			for _, p := range []string{"loop", "usr", "missing", "/"} {
				if fh, err := tr.Open(p); err == nil {
					fh.Close()
					t.Errorf("%s was opened", p)
				}
			}
		})
	}
}

// Nothing in an archive is written, linked or read outside the tree.
func TestUnpackStaysInside(t *testing.T) {
	for name, l := range map[string][]entry{
		"dots":          {file("../escaped", "x")},
		"dots inside":   {file("a/../../escaped", "x")},
		"absolute":      {file("/escaped", "x")},
		"no name":       {file("", "x")},
		"hard link":     {hard("mine", "../secret")},
		"absolute link": {hard("mine", "/etc/passwd")},
	} {
		dir, _, _, err := unpackIn(t, t.Context(), layer(t, l...), plenty, noAsk)
		var bad *Error
		if !errors.As(err, &bad) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), "escaped")); err == nil {
			t.Errorf("%s: it escaped", name)
		}
	}
	// Links that point out are what a system has; they count from the tree.
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir, tr, _, err := unpackIn(t, t.Context(), layer(t, link("up", "../../.."), file("up/one", "1"), link("abs", filepath.Dir(secret)), file("abs/secret", "mine"),
		link("read", secret)), plenty, noAsk)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(secret); string(b) != "secret" {
		t.Errorf("a file outside was changed: %q", b)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "one")); string(b) != "1" {
		t.Errorf("up/one: %q, %v", b, err)
	}
	fh, err := tr.Open("read")
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	if b, _ := io.ReadAll(fh); string(b) != "mine" {
		t.Errorf("a link was followed out of the tree: %q", b)
	}
}

func TestUnpackRefuses(t *testing.T) {
	good := layer(t, file("a", strings.Repeat("a", 10000)), file("b", "b"))
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	full := errors.New("no room")
	for name, c := range map[string]struct {
		b    []byte
		l    Limits
		ctx  context.Context
		room func() error
		want string
	}{
		"too many files": {b: good, l: Limits{Bytes: 1 << 30, Files: 1}, want: "over 1 files"},
		"too large":      {b: good, l: Limits{Bytes: 8192, Files: 10}, want: "MiB of files"},
		"cut":            {b: good[:3000], l: plenty, want: "unexpected EOF"},
		"cut gzip":       {b: zipped(t, good)[:60], l: plenty, want: "can't be read"},
		"no gzip":        {b: []byte{0x1f, 0x8b, 0, 0, 0}, l: plenty, want: "broken"},
		"zstd":           {b: []byte{0x28, 0xb5, 0x2f, 0xfd, 0, 0}, l: plenty, want: "zstd"},
		"not a tar":      {b: bytes.Repeat([]byte("no"), 1000), l: plenty, want: "can't be read"},
		"empty":          {b: nil, l: plenty, want: "no files"},
		"stopped":        {b: good, l: plenty, ctx: ended, want: "canceled"},
		// A bomb: little to download, much to write.
		"no room": {b: zipped(t, layer(t, file("zeros", strings.Repeat("\x00", askEvery+1)))), l: plenty, room: func() error { return full }, want: "no room"},
	} {
		if c.ctx == nil {
			c.ctx = t.Context()
		}
		if c.room == nil {
			c.room = noAsk
		}
		if _, _, _, err := unpackIn(t, c.ctx, c.b, c.l, c.room); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
