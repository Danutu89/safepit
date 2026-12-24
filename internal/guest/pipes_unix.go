//go:build unix

package guest

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// cmdPipes are the stdin, stdout and stderr of a command that ends when its
// process does. With those of os/exec, Wait also waits for what is copied, so a
// client that doesn't read delays how the command ended, and after waitDelay
// loses the rest of the output. They also belong to the agent's user: a script
// of another one that opens /dev/stderr would be refused.
type cmdPipes struct {
	child, parent []*os.File
	in            func() error
	awaitIn       bool
	out           []func() error
	done          chan error // one for each of out, and for in if awaitIn
}

// newPipes replaces the pipes c would get.
func newPipes(c *exec.Cmd) (*cmdPipes, error) {
	cred := c.SysProcAttr.Credential
	p := &cmdPipes{awaitIn: cred == nil}
	pipe := func() (r, w *os.File, err error) {
		if r, w, err = os.Pipe(); err == nil && cred != nil {
			err = r.Chown(int(cred.Uid), int(cred.Gid)) // both ends are one inode
			if err != nil {
				r.Close()
				w.Close()
			}
		}
		return r, w, err
	}
	if src := c.Stdin; src != nil {
		r, w, err := pipe()
		if err != nil {
			return nil, err
		}
		c.Stdin = r
		p.child, p.parent = append(p.child, r), append(p.parent, w)
		p.in = func() error {
			defer w.Close()
			_, err := io.Copy(w, src)
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return exec.ErrWaitDelay
			}
			return nil // a command may leave its input unread
		}
	}
	for _, out := range []*io.Writer{&c.Stdout, &c.Stderr} {
		dst := *out
		if dst == nil {
			continue
		}
		r, w, err := pipe()
		if err != nil {
			p.drop()
			return nil, err
		}
		*out = w
		p.child, p.parent = append(p.child, w), append(p.parent, r)
		p.out = append(p.out, func() error {
			defer r.Close()
			return copyOutput(dst, r)
		})
	}
	return p, nil
}

// started begins copying; the command has its own ends now.
func (p *cmdPipes) started() {
	closeAll(p.child)
	p.done = make(chan error, len(p.out)+1)
	if p.in != nil {
		go func() {
			if err := p.in(); p.awaitIn {
				p.done <- err
			}
		}()
	}
	for _, copyOut := range p.out {
		go func() { p.done <- copyOut() }()
	}
}

// wait returns the error of the command, which has just exited with err, once
// its output is copied, however long that takes. What it left behind with the
// pipes open gets waitDelay.
func (p *cmdPipes) wait(err error) error {
	defer closeAll(p.parent)
	until := time.Now().Add(waitDelay)
	for _, f := range p.parent {
		_ = f.SetDeadline(until) // fails on one that is closed already
	}
	n := len(p.out)
	if p.in != nil && p.awaitIn {
		n++
	}
	var held bool
	var lost error
	for range n {
		switch e := <-p.done; {
		case e == exec.ErrWaitDelay:
			held = true
		case e != nil:
			lost = e
		}
	}
	switch {
	case lost != nil:
		return &lostOutputError{exit: err, cause: lost}
	case held && err == nil:
		return exec.ErrWaitDelay
	}
	return err
}

// drop is for a command that didn't start.
func (p *cmdPipes) drop() {
	closeAll(p.child)
	closeAll(p.parent)
}

func closeAll(files []*os.File) {
	for _, f := range files {
		f.Close()
	}
}

// copyOutput copies what is written to r until its writers are gone or its
// deadline has passed, then only what is in it. The command had exited long
// before that, and a pipe keeps the order: all that it wrote is there. It
// returns exec.ErrWaitDelay if there is still a writer.
func copyOutput(dst io.Writer, r *os.File) error {
	_, err := io.Copy(dst, r)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		return err
	}
	// After its deadline r gives nothing more, even if there is something.
	if err := r.SetReadDeadline(time.Time{}); err != nil {
		return err
	}
	conn, err := r.SyscallConn()
	if err != nil {
		return err
	}
	left := 0
	if cerr := conn.Control(func(fd uintptr) { left, err = unix.IoctlGetInt(int(fd), fionread) }); cerr != nil || err != nil {
		return errors.Join(cerr, err)
	}
	buf := make([]byte, 32<<10)
	for {
		// Once left is 0, one more byte tells whether there is a writer.
		n, err := readNow(conn, buf[:min(max(left, 1), len(buf))])
		if errors.Is(err, syscall.EAGAIN) {
			return exec.ErrWaitDelay
		}
		if err != nil || n == 0 {
			return err
		}
		if _, err := dst.Write(buf[:n]); err != nil {
			return err
		}
		if left == 0 {
			return exec.ErrWaitDelay
		}
		left -= n
	}
}

// readNow reads what is there, without waiting: EAGAIN if there is nothing, 0
// if there won't be.
func readNow(conn syscall.RawConn, buf []byte) (n int, err error) {
	cerr := conn.Read(func(fd uintptr) bool {
		for {
			if n, err = syscall.Read(int(fd), buf); err != syscall.EINTR {
				return true
			}
		}
	})
	return max(n, 0), errors.Join(cerr, err)
}
