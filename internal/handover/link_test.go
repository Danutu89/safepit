package handover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// shortDir is a directory whose path leaves room for a socket.
func shortDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sp-ho-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func linkPair(t testing.TB) (a, b *Link) {
	t.Helper()
	path := filepath.Join(shortDir(t), "x.sock")
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := Dial(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*net.UnixConn{c, s} {
		if _, err := PeerPID(c); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
	}
	return NewLink(c), NewLink(s)
}

func TestFilesGoOverTheLink(t *testing.T) {
	a, b := linkPair(t)
	dir := t.TempDir()
	const n = 2*filesPerMessage + 7
	var files Files
	defer files.Close()
	for i := range n {
		f, err := os.Create(filepath.Join(dir, fmt.Sprint(i)))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(f, "file ", i)
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		files.Add(fmt.Sprint("f", i), f)
	}
	big := strings.Repeat("x", 3<<20)
	sent := make(chan error, 1)
	go func() {
		sent <- errors.Join(a.Send("state", map[string]string{"big": big}, &files), a.Send("next", 1, nil))
	}()
	m, err := b.Recv()
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var got map[string]string
	if err := m.Into(&got); err != nil || got["big"] != big || m.Kind != "state" {
		t.Fatalf("message %q with %d bytes: %v", m.Kind, len(got["big"]), err)
	}
	for i := range n {
		f := m.File(fmt.Sprint("f", i))
		if f == nil {
			t.Fatalf("file %d is missing", i)
		}
		text, err := io.ReadAll(f)
		if err != nil || string(text) != fmt.Sprint("file ", i) {
			t.Fatalf("file %d has %q: %v", i, text, err)
		}
		f.Close()
	}
	if m.File("f0") != nil || m.File("other") != nil {
		t.Error("a file was given twice, or one that never came")
	}
	if m, err := b.Recv(); err != nil || m.Kind != "next" {
		t.Fatalf("after the files: %+v %v", m, err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
}

func TestSocketIsOnlyForThisUserAndOneServer(t *testing.T) {
	path := filepath.Join(shortDir(t), "handover", "server.sock")
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", p, info.Mode(), err, want)
		}
	}
	if _, err := Listen(path); !errors.Is(err, ErrInUse) {
		t.Fatalf("a second server on the socket: %v", err)
	}
	// The one that takes over has it at once, and the old one may go later.
	next, err := Replace(path)
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	c, err := Dial(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	next.Close()
	if _, err := Dial(t.Context(), path); !errors.Is(err, ErrNoServer) {
		t.Fatalf("nobody listens: %v", err)
	}
	ln, err = Listen(path) // of a process that died
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	for _, name := range []string{"", ".x", "a/b", ".."} {
		if _, err := SocketPath("/data", name); err == nil {
			t.Errorf("%q names a server", name)
		}
	}
	if _, err := SocketPath("/"+strings.Repeat("d", maxSocketPath), "server"); err == nil {
		t.Error("a path that is too long is taken")
	}
}

func TestPeersAskEachOther(t *testing.T) {
	a, b := linkPair(t)
	hang := make(chan struct{})
	defer close(hang)
	var told atomic.Int32
	pa := NewPeer(a, func(*Message) (any, error) { return nil, errors.New("not this") })
	pb := NewPeer(b, func(m *Message) (any, error) {
		switch m.Kind {
		case "double":
			var n int
			err := m.Into(&n)
			return 2 * n, err
		case "told":
			told.Add(1)
		case "hang":
			<-hang
		}
		return nil, nil
	})
	if err := pa.Ask(t.Context(), "hang", nil, nil, 20*time.Millisecond); !errors.Is(err, ErrNoAnswer) {
		t.Errorf("no answer: %v", err)
	}
	if err := pa.Tell("told", nil); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pa.Ask(t.Context(), "double", 21, &n, 5*time.Second); err != nil || n != 42 || told.Load() != 1 {
		t.Errorf("answer %d, told %d: %v", n, told.Load(), err)
	}
	if err := pb.Ask(t.Context(), "x", nil, nil, 5*time.Second); err == nil || !strings.Contains(err.Error(), "not this") {
		t.Errorf("a refusal: %v", err)
	}
	asked := make(chan error, 1)
	go func() { asked <- pa.Ask(context.Background(), "hang", nil, nil, time.Minute) }()
	pb.Close()
	select {
	case err := <-asked:
		if err == nil {
			t.Error("the other side is gone, and the question has an answer")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a question waits for a process that is gone")
	}
	<-pa.Done()
}

func TestDoorSendsOn(t *testing.T) {
	path := filepath.Join(shortDir(t), "next.sock")
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	next := &http.Server{Handler: Doors(map[string]http.Handler{
		"public": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			fmt.Fprintf(w, "new %s %s %s from %s tls=%v vouched=%v xff=%q spoof=%q body=%s", r.Method, r.Host, r.URL, r.RemoteAddr,
				r.TLS != nil, Vouched(r), r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Safepit-Handover-Door"), b)
		}),
		"echo": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mine, theirs := net.Pipe()
			go io.Copy(theirs, theirs)
			_ = Splice(w, mine)
		}),
	})}
	go next.Serve(ln)
	defer next.Close()

	d := NewDoor("public", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "old") }))
	old := httptest.NewServer(d)
	defer old.Close()
	ask := func() (string, *http.Response) {
		req, _ := http.NewRequest("POST", old.URL+"/a%2Fb?q=1;2", strings.NewReader("hello"))
		req.Host = "api.example.com"
		req.Header.Set("X-Forwarded-For", "10.1.1.1")
		req.Header.Set("X-Safepit-Handover-Remote", "6.6.6.6:1")
		req.Header.Set("X-Safepit-Handover-Vouched", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b), resp
	}
	if got, _ := ask(); got != "old" {
		t.Fatalf("before: %q", got)
	}
	f := NewForward(path)
	defer f.Close()
	d.Move(f)
	got, resp := ask()
	if !strings.HasPrefix(got, "new POST api.example.com /a%2Fb?q=1;2 from 127.0.0.1:") ||
		!strings.HasSuffix(got, ` tls=false vouched=false xff="10.1.1.1" spoof="" body=hello`) || !resp.Close {
		t.Errorf("after: %q, close %v", got, resp.Close)
	}

	c, err := f.Dial(t.Context(), "echo", "/")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "ping")
	b := make([]byte, 4)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "ping" {
		t.Errorf("echo %q: %v", b, err)
	}
	if _, err := f.Dial(t.Context(), "nowhere", "/"); err == nil {
		t.Error("a door that isn't there opened")
	}
}

func TestPausedListenerLosesNoConnection(t *testing.T) {
	path := filepath.Join(shortDir(t), "p.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	p := NewPausable(ln)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })}
	go srv.Serve(p)
	defer srv.Close()
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return Dial(ctx, path) }}}
	get := func() chan error {
		done := make(chan error, 1)
		go func() {
			resp, err := c.Get("http://x/")
			if err == nil {
				resp.Body.Close()
			}
			done <- err
		}()
		return done
	}
	if err := <-get(); err != nil {
		t.Fatal(err)
	}
	p.Pause()
	waits := get()
	select {
	case err := <-waits:
		t.Fatalf("answered while it was paused: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	p.Resume()
	if err := <-waits; err != nil {
		t.Fatal(err)
	}
	// The same socket in "another process", while this one is paused.
	p.Pause()
	f, err := ListenerFile(ln)
	if err != nil {
		t.Fatal(err)
	}
	waits = get()
	next, err := Listener(f)
	if err != nil {
		t.Fatal(err)
	}
	p.Close()
	srv2 := &http.Server{Handler: srv.Handler}
	go srv2.Serve(next)
	defer srv2.Close()
	if err := <-waits; err != nil {
		t.Fatal(err)
	}
	if err := <-get(); err != nil {
		t.Fatalf("the path went with the first listener: %v", err)
	}
}
