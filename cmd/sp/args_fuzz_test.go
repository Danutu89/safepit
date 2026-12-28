package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// recorder answers every remote command well and keeps what it was asked.
type recorder struct {
	mu   sync.Mutex
	reqs []string
	ids  []string
}

func (s *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.reqs = append(s.reqs, fmt.Sprintf("%s %s %s", r.Method, r.RequestURI, body))
	id, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/sandboxes/"), "/")
	if r.URL.Path != "/v1/sandboxes" {
		s.ids = append(s.ids, id)
	}
	s.mu.Unlock()
	switch {
	case r.URL.Path == "/v1/sandboxes" && r.Method == http.MethodPost:
		w.WriteHeader(201)
		io.WriteString(w, `{"id":"sbnew","state":"running","template":"base","created_at":"2026-01-01T00:00:00Z"}`)
	case r.URL.Path == "/v1/sandboxes", rest == "files/list":
		io.WriteString(w, "[]")
	case r.Method == http.MethodDelete:
		w.WriteHeader(204)
	case rest == "exec" || rest == "exec/stream":
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"exit\",\"exit_code\":0}\n\n")
	case r.Method == http.MethodPut:
		io.WriteString(w, "{}")
	default:
		io.WriteString(w, "content")
	}
}

func (s *recorder) take() (reqs, ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reqs, ids = s.reqs, s.ids
	s.reqs, s.ids = nil, nil
	return reqs, ids
}

func runRemote(cmd string, args []string) error {
	switch cmd {
	case "create":
		return cmdCreate(args)
	case "ls":
		return cmdLs(args)
	case "rm":
		return cmdRm(args)
	case "cp":
		return cmdCp(args)
	}
	_, err := cmdExec(args)
	return err
}

// The flags of a remote command, wherever they are among the arguments,
// either mean what they mean at the front or stop the command before it asks
// a gateway anything. A gateway given with --url is the only one asked, and
// only about the sandboxes named.
func FuzzRemoteArgs(f *testing.F) {
	saved, other := &recorder{}, &recorder{}
	savedSrv, otherSrv := httptest.NewServer(saved), httptest.NewServer(other)
	f.Cleanup(savedSrv.Close)
	f.Cleanup(otherSrv.Close)
	home := f.TempDir()
	f.Setenv("HOME", home)
	f.Setenv("XDG_CONFIG_HOME", home)
	f.Setenv("SAFEPIT_URL", savedSrv.URL)
	f.Setenv("SAFEPIT_API_KEY", "sp_k")
	oldIn, oldOut, oldErr := cliIn, cliOut, cliErr
	f.Cleanup(func() { cliIn, cliOut, cliErr = oldIn, oldOut, oldErr })
	cliOut, cliErr = io.Discard, io.Discard

	up := filepath.Join(home, "up.txt")
	if err := os.WriteFile(up, []byte("up"), 0o644); err != nil {
		f.Fatal(err)
	}
	cmds := []string{"create", "ls", "rm", "exec", "cp"}
	flags := map[string][][]string{
		"create": {{"--template", "base"}, {"--timeout=1h"}, {"-e", "A=1"}, {"-e", "--url=x"}, {"--metadata", "k=v"}, {"--json"}, {"-json=false"}},
		"ls":     {{"--json"}, {"-q"}, {"-q=false"}},
		"rm":     {},
		"exec":   {{"-e", "A=1"}, {"--cwd", "/w"}, {"--user", "dev"}, {"--cwd=--url"}, {"--timeout", "5s"}, {"-i"}, {"-t"}, {"-it"}, {"--shell", "echo hi"}, {"--shell=ls --url x"}},
		"cp":     {{"-r"}, {"--r"}, {"-r=false"}},
	}
	words := map[string][]string{
		"create": {"sb1", "word"}, "ls": {"sb1"}, "rm": {"sb1", "sb2", "sb3"}, "exec": {"sb1", "sb2", "ls"},
		"cp": {"sb1:/x", "sb2:/y/", up, "-", "sb1:rel", "out"},
	}
	for c := range cmds {
		f.Add([]byte{byte(c)})
		f.Add([]byte{byte(c), 1, 1, 0, 1, 0, 9})
		f.Add([]byte{byte(c), 1, 1, 0, 1, 0, 0})
		f.Add([]byte{byte(c), 2, 1, 1, 0, 2, 2, 1, 5, 3})
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		r := &fuzzInput{in}
		cmd := cmds[int(r.next())%len(cmds)]
		var front, back [][]string
		url := r.next() % 3
		switch url {
		case 1:
			front = append(front, []string{"--url", otherSrv.URL})
		case 2:
			front = append(front, []string{"-url=" + otherSrv.URL})
		}
		if n := len(flags[cmd]); n > 0 {
			for i := r.next() % 4; i > 0; i-- {
				front = append(front, flags[cmd][int(r.next())%n])
			}
		}
		named := map[string]bool{}
		for i := r.next() % 4; i > 0; i-- {
			w := words[cmd][int(r.next())%len(words[cmd])]
			back = append(back, []string{w})
			id, _, _ := strings.Cut(w, ":")
			named[id] = true
		}
		var tail []string
		if cmd == "exec" && r.next()%3 > 0 {
			tail = []string{"--", "echo", "--url", savedSrv.URL, "sb9"}
		}
		run := func(units [][]string) (reqs []string, failed bool) {
			t.Chdir(t.TempDir())
			cliIn = strings.NewReader("in")
			var args []string
			for _, u := range units {
				args = append(args, u...)
			}
			args = append(args, tail...)
			err := runRemote(cmd, args)
			a, idsA := saved.take()
			b, idsB := other.take()
			if url != 0 && len(a) > 0 {
				t.Fatalf("%s %q asked the saved gateway: %q", cmd, args, a)
			}
			if url == 0 && len(b) > 0 {
				t.Fatalf("%s %q asked another gateway: %q", cmd, args, b)
			}
			for _, id := range append(idsA, idsB...) {
				if !named[id] {
					t.Fatalf("%s %q asked about %q", cmd, args, id)
				}
			}
			return append(a, b...), err != nil
		}
		want, wantErr := run(append(append([][]string{}, front...), back...))
		if cmd == "exec" {
			return // after the id nothing is a flag: TestExecTakesTheCommandAsItIs
		}
		// The flags keep their order, and so do the words.
		var mixed [][]string
		a, b := front, back
		for len(a)+len(b) > 0 {
			if len(b) == 0 || (len(a) > 0 && r.next()%2 == 0) {
				mixed, a = append(mixed, a[0]), a[1:]
			} else {
				mixed, b = append(mixed, b[0]), b[1:]
			}
		}
		got, gotErr := run(mixed)
		if gotErr && len(got) == 0 {
			return
		}
		if gotErr != wantErr || strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s %q (then %q) did %q (error: %v), with the flags first %q (error: %v)", cmd, mixed, tail, got, gotErr, want, wantErr)
		}
	})
}

// fuzzInput hands out the input byte by byte, then zeros.
type fuzzInput struct{ b []byte }

func (r *fuzzInput) next() byte {
	if len(r.b) == 0 {
		return 0
	}
	c := r.b[0]
	r.b = r.b[1:]
	return c
}

// KEY=VALUE flags keep every byte, or are refused.
func FuzzKeyValue(f *testing.F) {
	for _, s := range []string{"A=1", "A=", "=1", "A", "A=b=c", "A\x00=1", "A=\x00", " A = 1 ", "A=\xff"} {
		f.Add(s, "B=2")
	}
	f.Fuzz(func(t *testing.T, a, b string) {
		m, err := cliParseKV([]string{a, b}, "-e")
		want := map[string]string{}
		bad := false
		for _, s := range []string{a, b} {
			i := strings.IndexByte(s, '=')
			if i <= 0 || strings.Contains(s, "\x00") {
				bad = true
				break
			}
			want[s[:i]] = s[i+1:]
		}
		if bad != (err != nil) {
			t.Fatalf("%q, %q: error %v", a, b, err)
		}
		if !bad && fmt.Sprintf("%q", m) != fmt.Sprintf("%q", want) {
			t.Fatalf("%q, %q read as %q", a, b, m)
		}
	})
}
