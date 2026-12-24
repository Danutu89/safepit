//go:build linux || darwin

package guest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
)

const (
	// ptyStartWait is how long a new session waits for what to run.
	ptyStartWait = 30 * time.Second
	// hangupGrace is how long a command has after the SIGHUP of a terminal
	// that is gone.
	hangupGrace = 2 * time.Second
	// drainWait is how long the last output is waited for once the command has
	// exited: something it left behind may keep the terminal open.
	drainWait = 500 * time.Millisecond
	// maxHeld is the most a terminal holds of what was written to it. Linux
	// keeps some 20 KiB. gVisor keeps 128 KiB as they were written, where a tab
	// may be read as 8 spaces, and 4 KiB as they are read.
	maxHeld = 8*128<<10 + 4<<10
	// inputWait is how long input waits for a command that does not read.
	inputWait = 5 * time.Second
)

// handlePTY runs one command in a new terminal, for as long as the connection
// lasts. Being an active request, it keeps the sandbox from pausing.
func (s *Server) handlePTY(w http.ResponseWriter, r *http.Request) {
	conn, err := ptywire.Upgrade(w, r, ptywire.Protocol)
	if err != nil {
		return
	}
	defer conn.Close()
	conn = &ptyConn{ReadWriteCloser: conn}
	code, err := s.runPTY(conn)
	if err != nil {
		_ = ptywire.Write(conn, ptywire.Frame{Type: ptywire.Error, Data: []byte(strings.ToValidUTF8(err.Error(), "?"))})
		return
	}
	_ = ptywire.Write(conn, ptywire.ExitFrame(code))
}

// ptyConn lets the output, the pings and the last frame take turns. Close
// doesn't wait for a turn: it ends the write that has it.
type ptyConn struct {
	io.ReadWriteCloser
	mu sync.Mutex
}

func (c *ptyConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ReadWriteCloser.Write(p)
}

func readStart(conn io.ReadCloser) (req proto.PTYStartRequest, err error) {
	t := time.AfterFunc(ptyStartWait, func() { conn.Close() })
	defer t.Stop()
	f, err := ptywire.Read(conn)
	if err != nil {
		return req, err
	}
	if f.Type != ptywire.Start {
		return req, errors.New("the first frame must say what to start")
	}
	if err := json.Unmarshal(f.Data, &req); err != nil {
		return req, errors.New("bad start frame: " + err.Error())
	}
	return req, checkEnv(req.Env)
}

// loginShell is the shell of a session that names no command.
func loginShell() []string {
	for _, sh := range []string{"/bin/bash", "/usr/bin/bash"} {
		if st, err := os.Stat(sh); err == nil && st.Mode().IsRegular() {
			return []string{sh, "-l"}
		}
	}
	return []string{"/bin/sh", "-l"}
}

func (s *Server) runPTY(conn io.ReadWriteCloser) (code int, err error) {
	req, err := readStart(conn)
	if err != nil {
		return 0, err
	}
	if len(req.Cmd) == 0 && req.Shell == "" {
		req.Cmd = loginShell()
	}
	env := map[string]string{"TERM": "xterm-256color"}
	if req.Term != "" {
		env["TERM"] = req.Term
	}
	maps.Copy(env, req.Env)
	c, _, err := s.buildCmd(nil, proto.ExecRequest{Cmd: req.Cmd, Shell: req.Shell, Cwd: req.Cwd, Env: env, User: req.User})
	if err != nil {
		return 0, err
	}
	master, slave, err := openPTY()
	if err != nil {
		return 0, errors.New("no terminal: " + err.Error())
	}
	defer master.Close()
	defer slave.Close()
	if req.Rows == 0 {
		req.Rows = 24
	}
	if req.Cols == 0 {
		req.Cols = 80
	}
	if err := setWinsize(master, req.Rows, req.Cols); err != nil {
		return 0, err
	}
	c.Stdin, c.Stdout, c.Stderr = slave, slave, slave
	as := c.SysProcAttr.Credential
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0, Credential: as}
	if as != nil {
		// So that the user can open it by name, as tmux and gpg do. The
		// command has it open already, whether this works or not.
		_ = slave.Chown(int(as.Uid), int(as.Gid))
	}
	g := &cmdGroup{}
	if err := s.startPTY(c, g); err != nil {
		return 0, err
	}
	slave.Close() // the command has its own: once it is gone, reads end

	gone := make(chan struct{}) // the client left, or broke the protocol
	go func() {
		defer close(gone)
		s.ptyInput(conn, master)
	}()
	exited := make(chan struct{})
	output := make(chan struct{})
	var lost error
	go func() {
		defer close(output)
		lost = s.ptyOutput(conn, master, exited)
	}()
	// Output of no bytes: every client knows the frame.
	defer s.keepPinging(func() error {
		err := ptywire.Write(conn, ptywire.Frame{Type: ptywire.Stdout})
		if err != nil {
			conn.Close() // ends ptyInput
		}
		return err
	})()
	var waitErr error
	go func() {
		defer close(exited)
		waitErr = s.waitPTY(c, g)
	}()
	select {
	case <-exited:
	case <-gone:
		g.hangup()
		t := time.NewTimer(hangupGrace)
		defer t.Stop()
		select {
		case <-exited:
		case <-t.C:
		}
		// Also what ignored the SIGHUP while its leader left.
		g.kill()
		select {
		case <-exited:
		case <-output:
			master.Close() // on macOS an exit waits until its output is read, which nobody does now
			<-exited
		}
	}
	// Not a Close, with which goes what a slow client has yet to get.
	_ = master.SetReadDeadline(time.Now().Add(drainWait))
	select {
	case <-output:
	case <-time.After(drainWait):
		select {
		case <-output:
		case <-gone:
			return ptyEnd(waitErr, nil) // for nobody
		}
	}
	return ptyEnd(waitErr, lost)
}

// ptyEnd is how a session ends whose command Wait returned err for, and some of
// whose output could not be read if lost isn't nil.
func ptyEnd(err, lost error) (code int, _ error) {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code, err = 128+int(ws.Signal()), nil // as a shell says it
		}
	}
	if err != nil {
		var msg string
		if code, _, msg = exitInfo(err); msg != "" {
			return 0, errors.New(msg)
		}
	}
	if lost != nil {
		return 0, fmt.Errorf("%w; the command ended with exit code %d", &lostOutputError{cause: lost}, code)
	}
	return code, nil
}

func (s *Server) ptyInput(conn io.Reader, master *os.File) {
	wait := inputWait
	for {
		f, err := ptywire.Read(conn)
		if err != nil {
			return
		}
		s.touch()
		switch f.Type {
		case ptywire.Stdin:
			// What a command does not take is dropped, as a terminal with a
			// full buffer does: waiting on would hide that the client left.
			// Any other error is that of a command that has exited.
			_ = master.SetWriteDeadline(time.Now().Add(wait))
			wait = inputWait
			if _, err := master.Write(f.Data); errors.Is(err, os.ErrDeadlineExceeded) {
				wait = 10 * time.Millisecond
			}
		case ptywire.Resize:
			rows, cols, err := f.Size()
			if err != nil {
				return
			}
			_ = setWinsize(master, rows, cols)
		default:
			return
		}
	}
}

// ptyOutput copies the output until nobody has the terminal, however slow the
// client is. What the command left behind may have it still: after the read
// deadline of master, which comes once exited is closed, only what the command
// may have written is copied. The error is that some of it could not be read.
func (s *Server) ptyOutput(conn io.WriteCloser, master *os.File, exited <-chan struct{}) error {
	buf := make([]byte, 32<<10)
	left := maxHeld // the most there still is of what the command wrote
	// next passes on what read gives, and says whether to go on.
	next := func(read func([]byte) (int, error)) (bool, error) {
		over := false
		select {
		case <-exited:
			over = true
		default:
		}
		n, err := read(buf)
		if over {
			left -= n
		}
		if n > 0 {
			s.touch()
			if werr := ptywire.Write(conn, ptywire.Frame{Type: ptywire.Stdout, Data: buf[:n]}); werr != nil {
				conn.Close() // ends ptyInput too
				return false, nil
			}
		}
		if err == io.EOF || errors.Is(err, syscall.EIO) {
			return false, nil // EIO on Linux, once nobody has the terminal
		}
		return err == nil, err
	}
	for {
		if more, err := next(master.Read); errors.Is(err, os.ErrDeadlineExceeded) {
			break
		} else if !more {
			return err
		}
	}
	// After its deadline master gives nothing more, even if there is something.
	if err := master.SetReadDeadline(time.Time{}); err != nil {
		return err
	}
	rc, err := master.SyscallConn()
	if err != nil {
		return err
	}
	now := func(b []byte) (int, error) {
		n, err := readNow(rc, b)
		if n == 0 && err == nil {
			err = io.EOF
		}
		return n, err
	}
	for left > 0 {
		if more, err := next(now); errors.Is(err, syscall.EAGAIN) {
			return nil
		} else if !more {
			return err
		}
	}
	return nil
}

// startPTY is start for a command that leads a session. The agent cannot put a
// holder in the group of another session, so waitPTY ends what is left of it
// while the number is still the command's own.
func (s *Server) startPTY(c *exec.Cmd, g *cmdGroup) error {
	s.starting.RLock()
	defer s.starting.RUnlock()
	if s.closed {
		return errClosed
	}
	if err := c.Start(); err != nil {
		return startError(c, err)
	}
	g.pid, g.running = c.Process.Pid, true
	s.mu.Lock()
	s.ptys[g] = struct{}{}
	s.mu.Unlock()
	return nil
}

func (s *Server) waitPTY(c *exec.Cmd, g *cmdGroup) error {
	blockUntilExit(c.Process.Pid)
	g.mu.Lock()
	defer g.mu.Unlock()
	if s.cfg.SharedHost {
		killTree(g.pid)
	}
	err := c.Wait()
	g.running = false
	s.mu.Lock()
	delete(s.ptys, g)
	s.mu.Unlock()
	return err
}

// hangup is what a terminal does when it goes away.
func (g *cmdGroup) hangup() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.groupGone() {
		_ = unix.Kill(-g.pid, unix.SIGHUP)
		_ = unix.Kill(-g.pid, unix.SIGCONT)
	}
}

func setWinsize(f *os.File, rows, cols uint16) error {
	return controlFD(f, func(fd int) error {
		return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
	})
}

// controlFD keeps f in non-blocking mode, which Fd would end: a Close must
// wake up who is reading.
func controlFD(f *os.File, fn func(fd int) error) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) { ferr = fn(int(fd)) }); err != nil {
		return err
	}
	return ferr
}

// openMaster opens a new terminal and returns the path of its other side.
func openMaster(path string, name func(fd int) (string, error)) (master, slave *os.File, err error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	master = os.NewFile(uintptr(fd), path)
	var p string
	if err := controlFD(master, func(fd int) (err error) { p, err = name(fd); return err }); err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err = os.OpenFile(p, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}
