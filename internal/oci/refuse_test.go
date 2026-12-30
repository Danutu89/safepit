package oci

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// pullFails pulls and wants an error that a user may see, with want in it.
func pullFails(t *testing.T, r *registry, change func(*Puller), want string) {
	t.Helper()
	_, _, err := r.pull(t, change)
	var known *Error
	if err == nil || !strings.Contains(err.Error(), want) || !errors.As(err, &known) {
		t.Errorf("got %v, want %q", err, want)
	}
}

// Manifests that a registry gets wrong, or that are of no use here.
func TestPullRefusesManifests(t *testing.T) {
	blob := layer(t, file("a", "a"))
	config := func(os, arch string) []byte { return fmt.Appendf(nil, `{"os":%q,"architecture":%q}`, os, arch) }
	type m = map[string]any
	desc := func(b []byte) m { return m{"digest": sum(b), "size": len(b)} }
	good := config("linux", "amd64")
	for name, tc := range map[string]struct {
		manifest any
		config   []byte
		want     string
	}{
		"not JSON":          {"<html>", nil, "broken manifest"},
		"schema 1":          {m{"schemaVersion": 1, "config": desc(good), "layers": []any{desc(blob)}}, nil, "no image that this server can read"},
		"no layers":         {m{"schemaVersion": 2, "config": desc(good)}, nil, "no image that this server can read"},
		"no config":         {m{"schemaVersion": 2, "layers": []any{desc(blob)}}, nil, "no image that this server can read"},
		"a layer's digest":  {m{"schemaVersion": 2, "config": desc(good), "layers": []any{m{"digest": "sha256:../x", "size": 1}}}, nil, "broken manifest"},
		"a negative size":   {m{"schemaVersion": 2, "config": desc(good), "layers": []any{m{"digest": sum(blob), "size": -1}}}, nil, "broken manifest"},
		"a foreign layer":   {m{"schemaVersion": 2, "config": desc(good), "layers": []any{m{"mediaType": "application/vnd.docker.image.rootfs.foreign.diff.tar.gzip", "digest": sum(blob), "size": 1}}}, nil, "does not give out"},
		"an encrypted one":  {m{"schemaVersion": 2, "config": desc(good), "layers": []any{m{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip+encrypted", "digest": sum(blob), "size": 1}}}, nil, "does not give out"},
		"sizes over":        {m{"schemaVersion": 2, "config": desc(good), "layers": []any{m{"digest": sum(blob), "size": 1 << 20}, desc(blob)}}, nil, "over the limit of 1 MiB"},
		"sizes that wrap":   {m{"schemaVersion": 2, "config": desc(good), "layers": []any{m{"digest": sum(blob), "size": 1 << 20}, m{"digest": sum(blob), "size": int64(1<<63 - 1)}}}, nil, "over the limit of 1 MiB"},
		"a broken config":   {nil, []byte("{"), "broken configuration"},
		"another machine":   {nil, config("linux", "arm64"), "is for linux/arm64, and this server runs linux/amd64"},
		"another system":    {nil, config("windows", "amd64"), "is for windows/amd64"},
		"no config is sent": {m{"schemaVersion": 2, "config": desc([]byte("missing")), "layers": []any{desc(blob)}}, nil, "is not there"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRegistry(t, nil, blob)
			r.docs["blobs/"+sum(good)] = good
			doc := tc.manifest
			if tc.config != nil {
				r.docs["blobs/"+sum(tc.config)] = tc.config
				doc = m{"schemaVersion": 2, "config": desc(tc.config), "layers": []any{desc(blob)}}
			}
			b, err := json.Marshal(doc)
			if s, ok := doc.(string); ok {
				b, err = []byte(s), nil
			}
			if err != nil {
				t.Fatal(err)
			}
			r.docs["manifests/1"] = b
			pullFails(t, r, nil, tc.want)
		})
	}
	t.Run("too many layers", func(t *testing.T) {
		l := make([][]byte, maxLayers+1)
		for i := range l {
			l[i] = blob
		}
		pullFails(t, newRegistry(t, nil, l...), nil, "has 257 layers, over the 256 allowed")
	})
	t.Run("a huge manifest", func(t *testing.T) {
		r := newRegistry(t, nil, blob)
		r.docs["manifests/1"] = make([]byte, maxDocument+1)
		pullFails(t, r, nil, "a manifest is too big")
	})
	t.Run("the index points at nothing", func(t *testing.T) {
		r := newRegistry(t, nil, blob)
		for k := range r.docs {
			if strings.HasPrefix(k, "manifests/sha256") {
				delete(r.docs, k)
			}
		}
		pullFails(t, r, nil, "is not there")
	})
}

// front stands before the image of a registry: answer returns true when it
// took the request.
func front(t *testing.T, answer func(w http.ResponseWriter, r *http.Request) bool) *registry {
	r := newRegistry(t, nil, layer(t, file("a", "a")))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !answer(w, req) {
			r.ServeHTTP(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	r.Server = srv
	return r
}

func TestPullRefusedByTheRegistry(t *testing.T) {
	for code, tc := range map[int]struct {
		want  string
		asked int
	}{
		http.StatusForbidden:       {"only public images", 1},
		http.StatusTooManyRequests: {"try again later", 1},
		http.StatusTeapot:          {"the registry answered 418", 1},
		http.StatusBadGateway:      {"could not reach the registry: the registry answered 502", tries}, // it may pass
	} {
		asked := 0
		r := front(t, func(w http.ResponseWriter, _ *http.Request) bool { asked++; w.WriteHeader(code); return true })
		pullFails(t, r, nil, tc.want)
		if asked != tc.asked {
			t.Errorf("%d: asked %d times, want %d", code, asked, tc.asked)
		}
	}
}

// A login goes where the registry says only when that is safe, and is asked for
// once.
func TestPullLogin(t *testing.T) {
	login := func(challenge func(self string) string, answer func(w http.ResponseWriter)) *registry {
		var r *registry
		r = front(t, func(w http.ResponseWriter, req *http.Request) bool {
			switch {
			case req.URL.Path == "/token":
				if q := req.URL.Query(); q.Get("scope") != "repository:x/y:pull" || q.Get("a") != "b" {
					t.Errorf("login with %v", q)
				}
				answer(w)
			case req.Header.Get("Authorization") == "Bearer good":
				return false
			default:
				w.Header().Set("WWW-Authenticate", challenge(r.URL))
				w.WriteHeader(http.StatusUnauthorized)
			}
			return true
		})
		return r
	}
	here := func(self string) string { return `bearer realm="` + self + `/token?a=b"` }
	says := func(s string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { _, _ = io.WriteString(w, s) }
	}
	if _, _, err := login(here, says(`{"access_token":"good"}`)).pull(t, nil); err != nil {
		t.Errorf("with an access_token: %v", err)
	}
	never := func(http.ResponseWriter) { t.Error("logged in") }
	for name, tc := range map[string]struct {
		challenge func(string) string
		answer    func(http.ResponseWriter)
		want      string
	}{
		"basic":               {func(string) string { return `Basic realm="x"` }, never, "only public images"},
		"no realm":            {func(string) string { return `Bearer service="x"` }, never, "a login this server does not know"},
		"plain http away":     {func(string) string { return `Bearer realm="http://auth.example/token"` }, never, "a login this server does not know"},
		"another scheme":      {func(string) string { return `Bearer realm="file://localhost/etc/passwd"` }, never, "a login this server does not know"},
		"not a URL":           {func(string) string { return `Bearer realm="http://[/"` }, never, "a login this server does not know"},
		"no token":            {here, says(`{}`), "only public images"},
		"not JSON":            {here, says(`<html>`), "only public images"},
		"refused":             {here, func(w http.ResponseWriter) { w.WriteHeader(403); says(`{"token":"good"}`)(w) }, "only public images"},
		"a useless token":     {here, says(`{"token":"bad"}`), "only public images"},
		"a login that ails":   {here, func(w http.ResponseWriter) { w.WriteHeader(500) }, "the login of the registry answered 500"},
		"a login that is cut": {here, func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, "could not reach the registry"},
	} {
		t.Run(name, func(t *testing.T) { pullFails(t, login(tc.challenge, tc.answer), nil, tc.want) })
	}
}

func TestRedirectsAreCounted(t *testing.T) {
	r := front(t, func(w http.ResponseWriter, req *http.Request) bool {
		http.Redirect(w, req, req.URL.Path, http.StatusFound)
		return true
	})
	pullFails(t, r, nil, "redirects too often")
}

// A pull that is canceled ends with that, not with a word about the image.
func TestPullCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r := front(t, func(w http.ResponseWriter, req *http.Request) bool {
		if strings.Contains(req.URL.Path, "/blobs/") {
			cancel()
			<-req.Context().Done()
			return true
		}
		return false
	})
	ref, err := ParseRef(strings.TrimPrefix(r.URL, "http://") + "/x/y:1")
	if err != nil {
		t.Fatal(err)
	}
	p := &Puller{Client: &http.Client{}, Arch: "amd64", Limits: Limits{Bytes: 1 << 20, Files: 10}}
	if _, err := p.Pull(ctx, ref, t.TempDir(), t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	// Between two tries too.
	ctx, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	s := &session{Puller: p, ref: ref}
	if err := s.retry(ctx, func() error { return io.ErrUnexpectedEOF }); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("retry: %v", err)
	}
}

// Layers whose entries don't fit together are the image's fault.
func TestPullRefusesLayers(t *testing.T) {
	for name, tc := range map[string]struct {
		layers [][]byte
		want   string
	}{
		"a file for a directory":        {[][]byte{layer(t, file("a", "a"), file("a/b", "b"))}, "not a directory"},
		"a hard link to nothing":        {[][]byte{layer(t, hard("a", "none"))}, "no such file"},
		"a hard link in no directory":   {[][]byte{layer(t, hard("a", "none/b"))}, "no such file"},
		"a hard link to the top":        {[][]byte{layer(t, hard("a", "/"))}, "no name"},
		"a whiteout of nothing":         {[][]byte{layer(t, dir("d"), file("d/.wh.", ""))}, `a whiteout of ""`},
		"a whiteout of what is above":   {[][]byte{layer(t, file("d/x", "")), layer(t, file("d/.wh...", ""))}, `a whiteout of ".."`},
		"a whiteout below a file":       {[][]byte{layer(t, file("d", "")), layer(t, file("d/.wh.x", ""))}, "not a directory"},
		"gzip that is only a beginning": {[][]byte{{0x1f, 0x8b, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}}, "has a broken layer"},
	} {
		t.Run(name, func(t *testing.T) { pullFails(t, newRegistry(t, nil, tc.layers...), nil, tc.want) })
	}
}

// A second layer deletes from the ones below, not from itself, and a name that
// changes its kind leaves nothing of the old one.
func TestPullWhiteoutOfItsOwn(t *testing.T) {
	r := newRegistry(t, nil,
		layer(t, file("d/old", "old"), file("keep", "k")),
		layer(t, file("d/new", "new"), file("d/.wh.new", ""), file("d/.wh.old", ""), link("keep", "d/new")))
	dir, _, err := r.pull(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := tree(t, dir); got != "d/ d/new=new keep->d/new" {
		t.Errorf("tree %s", got)
	}
}

// Room is asked while a layer comes too: a disk that fills up stops the pull.
func TestAsking(t *testing.T) {
	full := errors.New("no room")
	asked := 0
	r := &asking{r: io.LimitReader(zeros{}, 3*askEvery), ask: func() error {
		if asked++; asked == 2 {
			return full
		}
		return nil
	}}
	n, err := io.Copy(io.Discard, r)
	if !errors.Is(err, full) || asked != 2 || n < 2*askEvery || n >= 3*askEvery {
		t.Errorf("%d bytes, asked %d times, %v", n, asked, err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// What is wrong with this machine is not blamed on the image.
func TestLayerError(t *testing.T) {
	ref, err := ParseRef("a:1")
	if err != nil {
		t.Fatal(err)
	}
	s := &session{ref: ref}
	var known *Error
	for _, e := range []error{syscall.ENOSPC, syscall.EDQUOT, syscall.EIO, fs.ErrPermission, context.Canceled} {
		if got := s.layerError(&fs.PathError{Op: "write", Path: "/srv/x", Err: e}); !errors.Is(got, e) || errors.As(got, &known) {
			t.Errorf("%v became %v", e, got)
		}
	}
	got := s.layerError(&fs.PathError{Op: "open", Path: "/srv/node/x", Err: syscall.ENOTDIR})
	if !errors.As(got, &known) || strings.Contains(got.Error(), "/srv/node") {
		t.Errorf("a path of this machine is in %v", got)
	}
}

func TestTreeEdges(t *testing.T) {
	d := t.TempDir()
	if _, err := NewTree(filepath.Join(d, "none")); err == nil {
		t.Error("opened a tree that is not there")
	}
	tr, err := NewTree(d)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	for from, to := range map[string]string{"loop": "loop", "up": "../../a", "chain": "sub/next", "sub/next": "file"} {
		if err := errors.Join(os.MkdirAll(filepath.Join(d, "sub"), 0o755), os.Symlink(to, filepath.Join(d, from))); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tr.WriteFile("a", strings.NewReader("a"), 0o600), tr.WriteFile("sub/file", strings.NewReader("f"), 0o600)); err != nil {
		t.Fatal(err)
	}
	// A link that climbs out of the tree stops at its top.
	for p, want := range map[string]bool{"loop": false, "up": true, "chain": true, "/": false, "a/x": false, "loop/x": false} {
		if tr.Exists(p) != want {
			t.Errorf("Exists(%s) is not %v", p, want)
		}
	}
	for _, p := range []string{"/", "a/x"} {
		if err := tr.WriteFile(p, strings.NewReader("x"), 0o600); err == nil {
			t.Errorf("wrote %s", p)
		}
	}
	// A file whose data does not come is an error, whatever is left of it.
	if err := tr.WriteFile("b", io.MultiReader(strings.NewReader("x"), io.LimitReader(failing{}, 1)), 0o600); err == nil {
		t.Error("wrote a file that was cut")
	}
	for _, name := range []string{"", ".", "..", "a/b"} {
		if err := tr.remove("", name); err == nil {
			t.Errorf("removed %q", name)
		}
	}
	// A device is left out, and what had its name is gone.
	if at, err := tr.add(&tar.Header{Name: "a", Typeflag: tar.TypeFifo}, nil); at != "" || err != nil || tr.Exists("a") {
		t.Errorf("a pipe: %q, %v", at, err)
	}
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("cut") }

// A server without room isn't a registry that can't be reached: it is asked
// once, and its error comes as it is.
func TestPullWithoutRoom(t *testing.T) {
	full := errors.New("the disk is full")
	asked := 0
	_, _, err := newRegistry(t, nil, layer(t, file("a", "a"))).pull(t, func(p *Puller) {
		p.Room = func() error { asked++; return full }
	})
	var known *Error
	if !errors.Is(err, full) || err.Error() != full.Error() || errors.As(err, &known) || asked != 1 {
		t.Errorf("asked %d times, %v", asked, err)
	}
}
