package guest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/authbundle"
	"github.com/Danutu89/safepit/internal/proto"
)

// AuthDir is where the sessions of the agents are, in a VM or a container. The
// OCI spec of the gVisor runtime mounts it too.
const AuthDir = "/run/safepit-auth"

// diskSuffix marks what an agent's directory was before it moved to memory.
const diskSuffix = ".safepit"

func (s *Server) authBase() string {
	if s.cfg.SystemTrust {
		return AuthDir
	}
	return filepath.Join(s.cfg.StateDir, "auth")
}

// authHome is HOME as the commands see it. Outside a VM or a container it has
// to be under Root: anything else is the developer's own home.
func (s *Server) authHome() (string, error) {
	home := s.snapshotEnv()["HOME"]
	if home == "" && s.cfg.SystemTrust {
		home = os.Getenv("HOME")
		for _, kv := range s.cfg.BaseEnv {
			if v, ok := strings.CutPrefix(kv, "HOME="); ok {
				home = v
			}
		}
		if home == "" || home == "/" {
			home = "/root"
		}
	}
	if !filepath.IsAbs(home) {
		return "", errors.New("the commands of this sandbox have no HOME")
	}
	home = filepath.Clean(home)
	if !s.cfg.SystemTrust {
		rel, err := filepath.Rel(s.cfg.Root, home)
		if err != nil || !filepath.IsLocal(rel) {
			return "", errors.New("HOME is outside the sandbox")
		}
	}
	return home, nil
}

// What a session passes through on its way in or out is a buffer of these
// handlers, cleared after: a snapshot has the whole memory of the guest, with
// what is only garbage by then. So no JSON around the files, and no answer
// through net/http, whose buffers outlive the request.

func (s *Server) handlePutAuth(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength < 0 || r.ContentLength > authbundle.MaxWire {
		answerAuth(w, http.StatusRequestEntityTooLarge, errBody("the session is too big"))
		return
	}
	buf := make([]byte, r.ContentLength)
	defer clear(buf)
	if _, err := io.ReadFull(r.Body, buf); err != nil {
		answerAuth(w, http.StatusBadRequest, errBody("the session did not arrive whole"))
		return
	}
	b, err := authbundle.Decode(buf)
	if err == nil {
		err = authbundle.Check(b)
	}
	if err != nil {
		answerAuth(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if err := s.putAuth(b); err != nil {
		answerAuth(w, http.StatusInternalServerError, errBody("agent session: "+err.Error()))
		return
	}
	answerAuth(w, http.StatusNoContent)
}

func errBody(msg string) []byte {
	b, _ := json.Marshal(proto.Error{Error: msg})
	return b
}

// answerAuth takes the connection from net/http, clears the buffer the request
// was read through, and writes the answer straight to the connection.
func answerAuth(w http.ResponseWriter, code int, body ...[]byte) {
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "agent session: "+err.Error())
		return
	}
	defer conn.Close()
	rw.Reader.Reset(zeros{})
	rw.Reader.Peek(rw.Reader.Size())
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	head := fmt.Sprintf("HTTP/1.1 %d %s\r\nConnection: close\r\n", code, http.StatusText(code))
	if code != http.StatusNoContent {
		size := 0
		for _, b := range body {
			size += len(b)
		}
		kind := "application/json"
		if code == http.StatusOK {
			kind = "application/octet-stream"
		}
		head += fmt.Sprintf("Content-Type: %s\r\nContent-Length: %d\r\n", kind, size)
	}
	for _, b := range append([][]byte{[]byte(head + "\r\n")}, body...) {
		if _, err := conn.Write(b); err != nil {
			return
		}
	}
}

// authAgent is the agent of a GET or a DELETE, and its directory in memory.
func (s *Server) authAgent(w http.ResponseWriter, r *http.Request) (authbundle.Agent, string, bool) {
	a, ok := authbundle.Get(r.URL.Query().Get("agent"))
	if !ok {
		writeErr(w, http.StatusBadRequest, "unknown agent")
		return a, "", false
	}
	return a, filepath.Join(s.authBase(), a.Name), true
}

func (s *Server) handleGetAuth(w http.ResponseWriter, r *http.Request) {
	a, dir, ok := s.authAgent(w, r)
	if !ok {
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		writeErr(w, http.StatusNotFound, "this sandbox has no session of "+a.Name)
		return
	}
	b := proto.AuthBundle{Agent: a.Name, Files: map[string]proto.AuthFile{}}
	for _, name := range a.Files {
		f, err := readSession(dir, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			writeErr(w, http.StatusUnprocessableEntity, "agent session: "+err.Error())
			return
		}
		defer clear(f.Data)
		b.Files[name] = f
	}
	parts, err := authbundle.Encode(b)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "agent session: "+err.Error())
		return
	}
	answerAuth(w, http.StatusOK, parts...)
}

func (s *Server) handleDeleteAuth(w http.ResponseWriter, r *http.Request) {
	a, dir, ok := s.authAgent(w, r)
	if !ok {
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if err := wipeSession(dir, a, nil); err != nil {
		writeErr(w, http.StatusInternalServerError, "agent session: "+err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) putAuth(b proto.AuthBundle) error {
	a, _ := authbundle.Get(b.Agent)
	home, err := s.authHome()
	if err != nil {
		return err
	}
	base := s.authBase()
	if s.cfg.SystemTrust {
		err = authMount(base)
	} else {
		err = os.MkdirAll(base, 0o700)
	}
	if err != nil {
		return err
	}
	dir := filepath.Join(base, a.Name)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	place := filepath.Join(home, a.Dir)
	if err := os.MkdirAll(filepath.Dir(place), 0o755); err != nil {
		return err
	}
	if a.FileLinks {
		if err := os.MkdirAll(place, 0o700); err != nil {
			return err
		}
		for _, name := range a.Files {
			if err := linkTo(filepath.Join(place, name), filepath.Join(dir, name)); err != nil {
				return err
			}
		}
	} else if err := moveToMemory(place, dir, a); err != nil {
		return err
	}
	if err := wipeSession(dir, a, b.Files); err != nil {
		return err
	}
	for name, f := range b.Files {
		path := filepath.Join(dir, name)
		if err := replaceFile(path, f.Data, 0o600); err != nil {
			return err
		}
		// What tells a session renewed in the sandbox from this one.
		if err := os.Chtimes(path, f.ModTime, f.ModTime); err != nil {
			return err
		}
	}
	return nil
}

// moveToMemory makes place a link to dir. What was at place stays on the disk,
// beside it, and is seen through dir.
func moveToMemory(place, dir string, a authbundle.Agent) error {
	if err := linkTo(place, dir); err != nil {
		return err
	}
	disk := place + diskSuffix
	for _, name := range append([]string{""}, a.Keep...) {
		if err := os.MkdirAll(filepath.Join(disk, name), 0o700); err != nil {
			return err
		}
	}
	// disk, then what later took the place of the link, if anything did.
	for n := 0; ; n++ {
		from := numbered(disk, n)
		names, err := os.ReadDir(from)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, e := range names {
			if slices.Contains(a.Files, e.Name()) {
				continue
			}
			err := os.Symlink(filepath.Join(from, e.Name()), filepath.Join(dir, e.Name()))
			if err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		}
	}
}

func numbered(path string, n int) string {
	if n == 0 {
		return path
	}
	return fmt.Sprintf("%s.%d", path, n)
}

// linkTo makes path a link to target. Another link is replaced; anything else
// is moved aside.
func linkTo(path, target string) error {
	st, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case st.Mode()&fs.ModeSymlink != 0:
		if to, err := os.Readlink(path); err == nil && to == target {
			return nil
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	default:
		for n := 0; ; n++ {
			aside := numbered(path+diskSuffix, n)
			if _, err := os.Lstat(aside); err == nil {
				continue
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err := os.Rename(path, aside); err != nil {
				return err
			}
			break
		}
	}
	return os.Symlink(target, path)
}

// readSession reads a session file. An agent may be writing it right now: a
// file that isn't whole is read again.
func readSession(dir, name string) (proto.AuthFile, error) {
	for try := 0; ; try++ {
		f, err := readRegular(filepath.Join(dir, name))
		if err == nil {
			err = authbundle.CheckFile(name, f.Data)
		}
		if err == nil || errors.Is(err, fs.ErrNotExist) || try == 4 {
			return f, err
		}
		clear(f.Data)
		time.Sleep(25 * time.Millisecond)
	}
}

// readRegular reads only a regular file: a link or a FIFO in its place is
// something of the sandbox, not a session. The data is in a buffer of its own,
// for the caller to clear.
func readRegular(path string) (proto.AuthFile, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return proto.AuthFile{}, err
	}
	if !st.Mode().IsRegular() {
		return proto.AuthFile{}, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return proto.AuthFile{}, err
	}
	defer f.Close()
	if st, err = f.Stat(); err != nil {
		return proto.AuthFile{}, err
	}
	buf := make([]byte, authbundle.MaxFile+1)
	n, err := io.ReadFull(f, buf)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = nil
	}
	return proto.AuthFile{Data: buf[:n], ModTime: st.ModTime()}, err
}

// wipeSession removes the session files from dir, with the temporary and lock
// files an agent made next to them, except those in keep: they are about to be
// replaced.
func wipeSession(dir string, a authbundle.Agent, keep map[string]proto.AuthFile) error {
	names, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range names {
		if _, ok := keep[e.Name()]; ok && e.Type().IsRegular() {
			continue
		}
		if !slices.ContainsFunc(a.Files, func(f string) bool { return strings.Contains(e.Name(), f) }) {
			continue
		}
		errs = append(errs, wipe(filepath.Join(dir, e.Name()), e.Type()))
	}
	return errors.Join(errs...)
}

// wipe removes path, a regular file only after its content is overwritten: a
// snapshot of the memory has the freed pages too.
func wipe(path string, t fs.FileMode) error {
	if t.IsRegular() {
		if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
			if st, err := f.Stat(); err == nil {
				io.CopyN(f, zeros{}, min(st.Size(), 1<<20))
			}
			f.Close()
		}
	}
	return os.RemoveAll(path)
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// authEnv is what the commands get in their environment from the sessions. An
// environment can't be cleared: this one token stays in the memory of the
// guest and of the commands, as SECURITY.md says.
func (s *Server) authEnv() []string {
	f, err := readRegular(filepath.Join(s.authBase(), "claude", authbundle.SetupTokenFile))
	tok := strings.TrimSpace(string(f.Data))
	clear(f.Data)
	if err != nil || tok == "" || strings.ContainsRune(tok, 0) {
		return nil
	}
	return []string{"CLAUDE_CODE_OAUTH_TOKEN=" + tok}
}
