// Package handover is how a running server gives its place to a new process of
// another version, without an end to what is under way: the link between the
// two, the listeners and locks that go over it, and the door through which the
// old process sends on what still reaches it.
//
// What a node or a gateway hands over is theirs to say (internal/node,
// internal/gateway), and internal/app puts it together. docs/design/UPGRADES.md
// has the whole of it.
package handover

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"
)

// Protocol is the version of what goes over the link. Two processes that don't
// have the same can't hand over.
const Protocol = 1

const (
	// maxMessage bounds what one message holds besides its files: the state of
	// some thousands of sandboxes.
	maxMessage = 64 << 20
	// filesPerMessage is how many files go with one byte: Linux takes 253.
	filesPerMessage = 200
	// maxFiles bounds those of one message.
	maxFiles = 100_000
)

// Message is what one side says to the other.
type Message struct {
	Kind string          `json:"kind"`
	ID   uint64          `json:"id,omitempty"` // of a question and its answer, see Peer
	Data json.RawMessage `json:"data,omitempty"`
	// Names are those of the files that come with it.
	Names []string `json:"names,omitempty"`

	files []*os.File
}

// File returns the file with this name, or nil, and gives it to the caller.
func (m *Message) File(name string) *os.File {
	for i, n := range m.Names {
		if n == name && i < len(m.files) {
			f := m.files[i]
			m.files[i] = nil
			return f
		}
	}
	return nil
}

// Close closes the files that nobody took.
func (m *Message) Close() {
	for i, f := range m.files {
		if f != nil {
			f.Close()
			m.files[i] = nil
		}
	}
}

// Into decodes what the message says. A field that this version doesn't know is
// no error: what may not be ignored has a message, or a protocol, of its own.
func (m *Message) Into(v any) error {
	if err := json.Unmarshal(m.Data, v); err != nil {
		return fmt.Errorf("handover: message %q: %w", m.Kind, err)
	}
	return nil
}

// Files are open files by name, in the order in which they are sent.
type Files struct {
	Names []string
	Files []*os.File
}

// Add adds a file, which the list closes.
func (f *Files) Add(name string, file *os.File) {
	f.Names, f.Files = append(f.Names, name), append(f.Files, file)
}

// Close closes this process's copies.
func (f *Files) Close() {
	for _, file := range f.Files {
		file.Close()
	}
	f.Names, f.Files = nil, nil
}

// Link is the Unix socket between the two processes.
type Link struct {
	c   *net.UnixConn
	wmu sync.Mutex
}

// NewLink makes a link of a connected Unix socket.
func NewLink(c *net.UnixConn) *Link { return &Link{c: c} }

// Close closes this side. The other one reads an end.
func (l *Link) Close() error { return l.c.Close() }

// SetDeadline bounds what is read and written from now on; the zero time doesn't.
func (l *Link) SetDeadline(t time.Time) error { return l.c.SetDeadline(t) }

// Send sends one message. files stay open here, and may be nil.
func (l *Link) Send(kind string, v any, files *Files) error { return l.send(kind, 0, v, files) }

func (l *Link) send(kind string, id uint64, v any, files *Files) error {
	if files == nil {
		files = &Files{}
	}
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("handover: message %q: %w", kind, err)
	}
	b, err := json.Marshal(Message{Kind: kind, ID: id, Data: data, Names: files.Names})
	if err != nil {
		return fmt.Errorf("handover: message %q: %w", kind, err)
	}
	if len(b) > maxMessage || len(files.Files) > maxFiles {
		return fmt.Errorf("handover: message %q is too large", kind)
	}
	l.wmu.Lock()
	defer l.wmu.Unlock()
	frame := make([]byte, 4, 4+len(b))
	binary.BigEndian.PutUint32(frame, uint32(len(b)))
	if _, err := l.c.Write(append(frame, b...)); err != nil {
		return fmt.Errorf("handover: send %q: %w", kind, err)
	}
	for rest := files.Files; len(rest) > 0; {
		n := min(len(rest), filesPerMessage)
		if err := l.sendFiles(rest[:n]); err != nil {
			return fmt.Errorf("handover: send the files of %q: %w", kind, err)
		}
		rest = rest[n:]
	}
	return nil
}

func (l *Link) sendFiles(files []*os.File) error {
	fds := make([]int, len(files))
	for i, f := range files {
		// Not Fd: it would make the file blocking, also for the other process.
		rc, err := f.SyscallConn()
		if err != nil {
			return err
		}
		if err := rc.Control(func(fd uintptr) { fds[i] = int(fd) }); err != nil {
			return err
		}
	}
	n, oobn, err := l.c.WriteMsgUnix([]byte{0}, syscall.UnixRights(fds...), nil)
	if err == nil && (n != 1 || oobn == 0) {
		err = io.ErrShortWrite
	}
	runtime.KeepAlive(files)
	return err
}

// Recv reads the next message. It reads no byte more than that.
func (l *Link) Recv() (*Message, error) {
	var head [4]byte
	if _, err := io.ReadFull(l.c, head[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(head[:])
	if size > maxMessage {
		return nil, errors.New("handover: the message is too large")
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(l.c, b); err != nil {
		return nil, unexpected(err)
	}
	m := new(Message)
	if err := json.Unmarshal(b, m); err != nil {
		return nil, fmt.Errorf("handover: %w", err)
	}
	if len(m.Names) > maxFiles {
		return nil, errors.New("handover: too many files")
	}
	for len(m.files) < len(m.Names) {
		files, err := l.recvFiles(min(len(m.Names)-len(m.files), filesPerMessage))
		m.files = append(m.files, files...)
		if err != nil {
			m.Close()
			return nil, fmt.Errorf("handover: the files of %q: %w", m.Kind, unexpected(err))
		}
	}
	return m, nil
}

func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (l *Link) recvFiles(want int) (files []*os.File, err error) {
	var b [1]byte
	oob := make([]byte, syscall.CmsgSpace(4*filesPerMessage))
	n, oobn, flags, _, err := l.c.ReadMsgUnix(b[:], oob)
	if err != nil {
		return nil, err
	}
	msgs, perr := syscall.ParseSocketControlMessage(oob[:oobn])
	for _, m := range msgs {
		fds, err := syscall.ParseUnixRights(&m)
		if err != nil {
			perr = errors.Join(perr, err)
			continue
		}
		for _, fd := range fds {
			syscall.CloseOnExec(fd)
			files = append(files, os.NewFile(uintptr(fd), "handed over"))
		}
	}
	switch {
	case perr != nil:
		return files, perr
	case n == 0:
		return files, io.EOF
	case flags&syscall.MSG_CTRUNC != 0 || len(files) != want:
		return files, fmt.Errorf("%d files came, not %d: is the limit of open files too low?", len(files), want)
	}
	return files, nil
}

// ListenerFile is a copy of the descriptor of a TCP or Unix listener, for the
// other process: the queue of connections that wait is the same one. The path
// of a Unix listener stays when this process closes its own.
func ListenerFile(ln net.Listener) (*os.File, error) {
	switch ln := ln.(type) {
	case *net.UnixListener:
		ln.SetUnlinkOnClose(false)
		return ln.File()
	case interface{ File() (*os.File, error) }:
		return ln.File()
	}
	return nil, fmt.Errorf("handover: a listener of the kind %T can't be handed over", ln)
}

// Listener makes a listener of a file that ListenerFile made, and closes it.
func Listener(f *os.File) (net.Listener, error) {
	defer f.Close()
	ln, err := net.FileListener(f)
	if err != nil {
		return nil, fmt.Errorf("handover: %w", err)
	}
	return ln, nil
}
