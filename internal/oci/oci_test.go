package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestParseRef(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	for in, want := range map[string]string{
		"alpine": "docker.io/library/alpine:latest", "python:3.12-slim": "docker.io/library/python:3.12-slim", "me/app": "docker.io/me/app:latest",
		"docker.io/me/app:1": "docker.io/me/app:1", "ghcr.io/o/i/x:v1": "ghcr.io/o/i/x:v1", "localhost:5000/a": "localhost:5000/a:latest",
		"alpine:3@" + d: "docker.io/library/alpine@" + d, "reg.example:8443/a_b/c--d@" + d: "reg.example:8443/a_b/c--d@" + d, "[::1]:5000/a": "[::1]:5000/a:latest",
	} {
		if r, err := ParseRef(in); err != nil || r.String() != want {
			t.Errorf("%s: %s, %v", in, r, err)
		}
	}
	for _, in := range []string{"", " ", "Alpine", "a:", "a:b:c", "a@sha256:1", "a@md5:" + strings.Repeat("a", 64), "../a", "a//b", "http://a.b/c", "a.b/", "a.b/../c",
		"user@host.x/a", "a.b?x/c", "a.b#/c", "a b", "a\n", "a.b:123456/c", "-a.b/c", strings.Repeat("a", 600), "a/b?c", "a/%2e%2e/b"} {
		if r, err := ParseRef(in); err == nil {
			t.Errorf("%q was read as %s", in, r)
		}
	}
	for in, want := range map[string]string{"alpine": "https://registry-1.docker.io/v2/", "a.b/c": "https://a.b/v2/", "localhost:5/a": "http://localhost:5/v2/",
		"127.0.0.1/a": "http://127.0.0.1/v2/", "localhost.evil.x/a": "https://localhost.evil.x/v2/"} {
		if r, err := ParseRef(in); err != nil || r.base() != want {
			t.Errorf("%s: %s, %v", in, r.base(), err)
		}
	}
}

type entry struct {
	tar.Header
	data string
}

func file(name, data string) entry {
	return entry{tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644}, data}
}
func dir(name string) entry {
	return entry{tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755}, ""}
}
func link(name, to string) entry {
	return entry{tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: to}, ""}
}
func hard(name, to string) entry {
	return entry{tar.Header{Name: name, Typeflag: tar.TypeLink, Linkname: to}, ""}
}

func layer(t testing.TB, l ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range l {
		e.Size = int64(len(e.data))
		if err := tw.WriteHeader(&e.Header); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func zipped(t testing.TB, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	zw.Write(b)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(h[:])
}

// registry is one on this machine, with one image: x/y:1.
type registry struct {
	*httptest.Server
	mu    sync.Mutex
	docs  map[string][]byte
	fail  map[string]int // answers of a path that break off
	login bool
	asked []string
}

func newRegistry(t testing.TB, env []string, layers ...[]byte) *registry {
	t.Helper()
	r := &registry{docs: map[string][]byte{}, fail: map[string]int{}}
	desc := func(b []byte) map[string]any {
		r.docs["blobs/"+sum(b)] = b
		return map[string]any{"digest": sum(b), "size": len(b)}
	}
	doc := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	l := []any{}
	for _, b := range layers {
		l = append(l, desc(b))
	}
	m := doc(map[string]any{"schemaVersion": 2, "layers": l,
		"config": desc(doc(map[string]any{"os": "linux", "architecture": "amd64", "config": map[string]any{"Env": env}}))})
	r.docs["manifests/"+sum(m)] = m
	of := func(os, arch, variant, digest string) map[string]any {
		return map[string]any{"digest": digest, "size": 1, "platform": map[string]string{"os": os, "architecture": arch, "variant": variant}}
	}
	none := "sha256:" + strings.Repeat("0", 64)
	r.docs["manifests/1"] = doc(map[string]any{"schemaVersion": 2, "manifests": []any{
		of("windows", "amd64", "", none), of("linux", "arm64", "v8", none), of("unknown", "unknown", "", none), of("linux", "amd64", "", sum(m))}})
	r.Server = httptest.NewServer(r)
	t.Cleanup(r.Close)
	return r
}

func (r *registry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.URL.Path == "/login" {
		if req.URL.Query().Get("scope") == "repository:x/y:pull" && req.URL.Query().Get("service") == "s" {
			fmt.Fprint(w, `{"token":"open"}`)
		}
		return
	}
	if r.login && req.Header.Get("Authorization") != "Bearer open" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+r.URL+`/login",service="s"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	path, ok := strings.CutPrefix(req.URL.Path, "/v2/x/y/")
	r.asked = append(r.asked, path)
	b, found := r.docs[path]
	if !ok || !found {
		http.NotFound(w, req)
		return
	}
	if r.fail[path] > 0 {
		r.fail[path]--
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		w.Write(b[:len(b)/2])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	w.Write(b)
}

func (r *registry) pull(t testing.TB, change func(*Puller)) (dir string, img *Image, err error) {
	t.Helper()
	ref, err := ParseRef(strings.TrimPrefix(r.URL, "http://") + "/x/y:1")
	if err != nil {
		t.Fatal(err)
	}
	p := &Puller{Client: NewClient((&net.Dialer{}).DialContext), Arch: "amd64", Limits: Limits{Bytes: 1 << 20, Files: 1000}}
	if change != nil {
		change(p)
	}
	dir, work := t.TempDir(), t.TempDir()
	img, err = p.Pull(t.Context(), ref, dir, work)
	if left, _ := os.ReadDir(work); len(left) != 0 {
		t.Errorf("left in the work directory: %v", left)
	}
	return dir, img, err
}

// tree lists the files under dir with what is in them.
func tree(t testing.TB, dir string) string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		switch {
		case d.IsDir():
			rel += "/"
		case d.Type()&fs.ModeSymlink != 0:
			to, _ := os.Readlink(p)
			rel += "->" + to
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rel += "=" + string(b)
		}
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, " ")
}

func TestPull(t *testing.T) {
	setuid := file("usr/bin/su", "su")
	setuid.Mode = 0o4755
	r := newRegistry(t, []string{"PATH=/opt/bin:/bin", "A=b"},
		zipped(t, layer(t, dir("./"), dir("usr/"), dir("usr/bin/"), link("bin", "usr/bin"), link("var/run", "/run"), file("bin/sh", "old"), setuid,
			dir("etc/"), file("etc/a", "a"), file("etc/b", "b"), dir("gone/"), file("gone/x", "x"), dir("redone/"), file("redone/old", "old"),
			dir("both/sub/"), file("both/sub/old", "old"), file("both/old", "old"), file("wasfile", "f"), dir("wasdir/"), file("wasdir/f", "f"))),
		layer(t, file("bin/sh", "new"), hard("bin/ash", "/bin/sh"), file("etc/.wh.a", ""), file(".wh.gone", ""), file("var/run/pid", "1"),
			dir("redone/"), file("redone/new", "new"), file("redone/.wh..wh..opq", ""), dir("both/sub"), file("both/sub/new", "new"), file("both/.wh..wh..opq", ""),
			dir("wasfile"), file("wasfile/f", "d"), file("wasdir", "file"), entry{tar.Header{Name: "dev/null", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3}, ""},
			file("none/.wh.x", ""), file("none/.wh..wh..opq", ""), hard("etc/hard", "etc/b")),
	)
	r.login = true
	for k := range r.docs {
		r.fail[k] = 1 // every answer breaks off once
	}
	got, img, err := r.pull(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if img.Architecture != "amd64" || !slices.Equal(img.Env, []string{"PATH=/opt/bin:/bin", "A=b"}) || !digest.MatchString(img.Digest) {
		t.Errorf("image %+v", img)
	}
	const want = "bin->usr/bin both/ both/sub/ both/sub/new=new dev/ etc/ etc/b=b etc/hard=b redone/ redone/new=new run/ run/pid=1 " +
		"usr/ usr/bin/ usr/bin/ash=new usr/bin/sh=new usr/bin/su=su var/ var/run->/run wasdir=file wasfile/ wasfile/f=d"
	if have := tree(t, got); have != want {
		t.Errorf("got  %s\nwant %s", have, want)
	}
	if fi, err := os.Stat(filepath.Join(got, "usr/bin/su")); err != nil || fi.Mode()&fs.ModeSetuid == 0 || fi.Mode().Perm() != 0o755 {
		t.Errorf("su is %v, %v", fi.Mode(), err)
	}
}

// Nothing in an image reaches out of its directory.
func TestPullStaysInside(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	up := strings.Repeat("../", 40)
	for name, l := range map[string][]entry{
		"dots":           {file(up+victim[1:], "x")},
		"absolute":       {file(victim, "x")},
		"link":           {link("l", outside), file("l/victim", "x")},
		"relative link":  {link("l", up+outside[1:]), file("l/victim", "x")},
		"link to a file": {link("l", victim), file("l", "x")},
		"hard link":      {hard("l", victim), file("l", "x")},
		"hard link up":   {link("d", outside), hard("l", "d/victim")},
		"whiteout":       {link("l", outside), file("l/.wh.victim", "")},
		"opaque":         {link("l", outside), file("l/.wh..wh..opq", "")},
		"whiteout up":    {file("a/.wh...", ""), file(".wh..", "")},
		"dir":            {link("l", outside), dir("l"), dir("l/victim")},
	} {
		t.Run(name, func(t *testing.T) {
			got, _, err := newRegistry(t, nil, layer(t, l[:1]...), layer(t, l[1:]...)).pull(t, nil)
			if b, rerr := os.ReadFile(victim); rerr != nil || string(b) != "safe" {
				t.Fatalf("it changed a file outside: %q, %v (%v)", b, rerr, err)
			}
			if fi, err := os.Stat(victim); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("it changed a file outside: %v, %v", fi, err)
			}
			if l, _ := os.ReadDir(outside); len(l) != 1 {
				t.Fatalf("it made files outside: %v", l)
			}
			if have := tree(t, got); strings.Contains(have, "safe") {
				t.Fatalf("it has a file from outside: %s", have)
			}
		})
	}
}

func TestPullRefuses(t *testing.T) {
	base := layer(t, file("a", "a"))
	pull := func(t *testing.T, r *registry, change func(*Puller), want string) {
		t.Helper()
		_, _, err := r.pull(t, change)
		var known *Error
		if err == nil || !strings.Contains(err.Error(), want) || !errors.As(err, &known) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
	r := newRegistry(t, nil, base)
	r.docs["blobs/"+sum(base)] = append(base[:len(base)-1:len(base)-1], 1)
	pull(t, r, nil, "not what its digest says")
	r = newRegistry(t, nil, base)
	r.docs["blobs/"+sum(base)] = append(base[:len(base):len(base)], 1)
	pull(t, r, nil, "not what its digest says")
	r = newRegistry(t, nil, base)
	for k := range r.docs {
		if strings.HasPrefix(k, "manifests/sha256") {
			r.docs[k] = append(r.docs[k], ' ')
		}
	}
	pull(t, r, nil, "something else than sha256:")
	pull(t, newRegistry(t, nil, append([]byte{0x28, 0xb5, 0x2f, 0xfd}, base...)), nil, "zstd")
	pull(t, newRegistry(t, nil, []byte("no archive at all, but long enough to be taken for the start of one")), nil, "can't be unpacked")
	pull(t, newRegistry(t, nil, zipped(t, base)[:40]), nil, "can't be unpacked")
	pull(t, newRegistry(t, nil, base), func(p *Puller) { p.Arch = "riscv64" }, "nothing for linux/riscv64 (it has: arm64, amd64)")
	big := zipped(t, layer(t, file("zeros", strings.Repeat("\x00", 2<<20))))
	pull(t, newRegistry(t, nil, big), nil, "over the limit of 1 MiB")
	pull(t, newRegistry(t, nil, layer(t, file("a", ""), file("b", ""), file("c", ""))), func(p *Puller) { p.Limits.Files = 2 }, "over 2 files")
	pull(t, newRegistry(t, nil, layer(t, link("l", "l"), file("l/x", ""))), nil, "loop of symlinks")
	r = newRegistry(t, nil, base)
	delete(r.docs, "manifests/1")
	pull(t, r, nil, "not public")
	r = newRegistry(t, nil, base)
	r.fail["blobs/"+sum(base)] = tries
	pull(t, r, nil, "could not reach the registry")
	r = newRegistry(t, nil, base)
	r.Close()
	pull(t, r, nil, "could not reach the registry")

	full := errors.New("no room")
	if _, _, err := newRegistry(t, nil, base).pull(t, func(p *Puller) { p.Room = func() error { return full } }); err == nil || !strings.Contains(err.Error(), "no room") {
		t.Errorf("without room: %v", err)
	}
}

// A registry on the internet cannot send the server to one without TLS.
func TestNoRedirectToPlainHTTP(t *testing.T) {
	c := NewClient(nil)
	req := func(u string) *http.Request {
		r, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if err := c.CheckRedirect(req("http://cdn.example/x"), []*http.Request{req("https://reg.example/v2/")}); err == nil {
		t.Error("followed to plain http")
	}
	if err := c.CheckRedirect(req("https://cdn.example/x"), []*http.Request{req("https://reg.example/v2/")}); err != nil {
		t.Error(err)
	}
}

func TestTree(t *testing.T) {
	d := t.TempDir()
	if err := errors.Join(os.MkdirAll(filepath.Join(d, "usr/sbin"), 0o755), os.Symlink("usr/sbin", filepath.Join(d, "sbin")), os.Symlink("/etc/other", filepath.Join(d, "lnk"))); err != nil {
		t.Fatal(err)
	}
	tr, err := NewTree(d)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	if err := errors.Join(tr.WriteFile("/sbin/agent", strings.NewReader("one"), 0o755), tr.WriteFile("/sbin/agent", strings.NewReader("two"), 0o755),
		tr.Mkdir("/tmp", 0o777|fs.ModeSticky), tr.Mkdir("/a/b", 0o700), tr.Mkdir("/sbin", 0o700)); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, d); got != "a/ a/b/ lnk->/etc/other sbin->usr/sbin tmp/ usr/ usr/sbin/ usr/sbin/agent=two" {
		t.Errorf("tree %s", got)
	}
	if fi, err := os.Stat(filepath.Join(d, "tmp")); err != nil || fi.Mode().Perm() != 0o777 || fi.Mode()&fs.ModeSticky == 0 {
		t.Errorf("/tmp is %v, %v", fi.Mode(), err)
	}
	for p, want := range map[string]bool{"/sbin/agent": true, "sbin": true, "/lnk": false, "/none/x": false, "/a": true} {
		if tr.Exists(p) != want {
			t.Errorf("Exists(%s) is not %v", p, want)
		}
	}
}
