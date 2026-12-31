// Package ptywire is what an interactive terminal session (Protocol) and a TCP
// tunnel (TCPProtocol) speak, over an HTTP/1.1 connection that was upgraded to
// it (client to guest agent) or one frame per WebSocket message (client to
// gateway): a type, the length of the payload in 4 bytes, big endian, and the
// payload.
package ptywire

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
)

// Protocol is the value of the Upgrade header of a terminal session.
const Protocol = "safepit-pty"

// TCPProtocol is the value of the Upgrade header of a TCP tunnel to a port of
// the sandbox. Its frames are TCPData, TCPEnd and, from the guest, TCPError.
const TCPProtocol = "safepit-tcp"

// Types of frames.
const (
	Start  byte = 0x00 // JSON proto.PTYStartRequest, the first one of the client
	Stdin  byte = 0x01
	Stdout byte = 0x02
	Resize byte = 0x03 // rows and columns, 2 bytes each
	Exit   byte = 0x04 // exit code, 4 bytes signed; the last one of the server
	Error  byte = 0x05 // UTF-8 text; the last one of the server
)

// Types of the frames of a TCP tunnel. Each direction ends on its own with
// TCPEnd (a half-close, as TCP's FIN); the tunnel is over once both did, or
// after a TCPError.
const (
	TCPData  byte = 0x10
	TCPEnd   byte = 0x11 // empty: this side sends nothing more
	TCPError byte = 0x12 // UTF-8 text; the last one of the guest
	// TCPPing, from the guest, asks the gateway for a TCPPong: a connection
	// that died without a word (a fork on gVisor does that to its source's)
	// otherwise keeps the guest's end, and the sandbox, busy for ever.
	TCPPing byte = 0x13 // empty
	TCPPong byte = 0x14 // empty
)

const (
	// MaxData is the most stdin or stdout in a frame.
	MaxData = 64 << 10
	// maxStart bounds the command and its environment.
	maxStart = 1 << 20
	header   = 5
)

// Frame is one message.
type Frame struct {
	Type byte
	Data []byte
}

// HeaderSize is what comes before the payload of a frame.
const HeaderSize = header

// Header reads the HeaderSize bytes of h: the type of the frame, and how long
// its payload is.
func Header(h []byte) (typ byte, size int) {
	return h[0], int(binary.BigEndian.Uint32(h[1:HeaderSize]))
}

func limit(typ byte) int {
	switch typ {
	case Start:
		return maxStart
	case TCPEnd, TCPPing, TCPPong:
		return 0
	}
	return MaxData
}

// Append adds f to b as it goes on the wire.
func Append(b []byte, f Frame) []byte {
	b = append(b, f.Type)
	b = binary.BigEndian.AppendUint32(b, uint32(len(f.Data)))
	return append(b, f.Data...)
}

// Write sends f with a single Write.
func Write(w io.Writer, f Frame) error {
	if len(f.Data) > limit(f.Type) {
		return fmt.Errorf("pty: %d bytes in a frame", len(f.Data))
	}
	_, err := w.Write(Append(make([]byte, 0, header+len(f.Data)), f))
	return err
}

// Read reads the next frame. io.EOF means that the other side closed between
// two of them.
func Read(r io.Reader) (Frame, error) {
	var h [header]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return Frame{}, err
	}
	f := Frame{Type: h[0]}
	n := binary.BigEndian.Uint32(h[1:])
	if n > uint32(limit(f.Type)) {
		return Frame{}, fmt.Errorf("pty: a frame of %d bytes", n)
	}
	f.Data = make([]byte, n)
	if _, err := io.ReadFull(r, f.Data); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return Frame{}, err
	}
	return f, nil
}

// Parse reads b as exactly one frame.
func Parse(b []byte) (Frame, error) {
	if len(b) < header || uint64(binary.BigEndian.Uint32(b[1:header])) != uint64(len(b)-header) || len(b)-header > limit(b[0]) {
		return Frame{}, errors.New("pty: not a frame")
	}
	return Frame{Type: b[0], Data: b[header:]}, nil
}

// StartFrame is the first frame of the client.
func StartFrame(req proto.PTYStartRequest) (Frame, error) {
	b, err := json.Marshal(req)
	return Frame{Type: Start, Data: b}, err
}

// ResizeFrame tells the new size of the terminal.
func ResizeFrame(rows, cols uint16) Frame {
	b := binary.BigEndian.AppendUint16(nil, rows)
	return Frame{Type: Resize, Data: binary.BigEndian.AppendUint16(b, cols)}
}

// Size is what a Resize frame says.
func (f Frame) Size() (rows, cols uint16, err error) {
	if f.Type != Resize || len(f.Data) != 4 {
		return 0, 0, errors.New("pty: not a resize")
	}
	return binary.BigEndian.Uint16(f.Data), binary.BigEndian.Uint16(f.Data[2:]), nil
}

// ExitFrame ends the session with the exit code of the command.
func ExitFrame(code int) Frame {
	return Frame{Type: Exit, Data: binary.BigEndian.AppendUint32(nil, uint32(int32(code)))}
}

// Code is what an Exit frame says.
func (f Frame) Code() (int, error) {
	if f.Type != Exit || len(f.Data) != 4 {
		return 0, errors.New("pty: not an exit")
	}
	return int(int32(binary.BigEndian.Uint32(f.Data))), nil
}

// Upgrade answers 101 with protocol and hands over the connection. After an
// error it has already answered.
func Upgrade(w http.ResponseWriter, r *http.Request, protocol string) (io.ReadWriteCloser, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), protocol) {
		w.Header().Set("Upgrade", protocol)
		http.Error(w, "this endpoint only speaks "+protocol, http.StatusUpgradeRequired)
		return nil, errors.New("pty: not an upgrade")
	}
	c, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "the connection cannot be upgraded", http.StatusInternalServerError)
		return nil, err
	}
	if _, err := io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+protocol+"\r\n\r\n"); err != nil {
		c.Close()
		return nil, err
	}
	return upgraded{rw.Reader, c}, nil
}

// upgraded reads first what the HTTP server had already buffered.
type upgraded struct {
	r *bufio.Reader
	io.WriteCloser
}

func (u upgraded) Read(p []byte) (int, error) { return u.r.Read(p) }

// StatusError is an answer other than 101.
type StatusError struct {
	Response *http.Response // with its body, which the caller closes
}

func (e *StatusError) Error() string { return "pty: " + e.Response.Status }

// Dial upgrades a connection to url to protocol, over a transport that speaks
// HTTP/1.1. ctx ends the session too.
func Dial(ctx context.Context, rt http.RoundTripper, u string, h http.Header, protocol string) (io.ReadWriteCloser, error) {
	to, err := url.Parse(u)
	if err != nil {
		return nil, err
	}
	req := (&http.Request{Method: http.MethodPost, URL: to, Host: to.Host, Header: h.Clone()}).WithContext(ctx)
	if req.Header == nil {
		req.Header = http.Header{}
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", protocol)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, &StatusError{resp}
	}
	c, ok := resp.Body.(io.ReadWriteCloser)
	if !ok || !strings.EqualFold(resp.Header.Get("Upgrade"), protocol) {
		resp.Body.Close()
		return nil, errors.New("pty: the server did not upgrade the connection")
	}
	return c, nil
}
