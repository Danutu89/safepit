// Package servicelink carries the connections of a sandbox to services of its
// host: the guest-agent has one end, the node the other, and between them is a
// vsock connection (Firecracker) or a Unix socket (the other runtimes).
//
// A link carries frames: the length of the data in 4 bytes, big endian, and the
// data. The first one, from the guest, has the name of the service. Then both
// sides send what their program sends, and an empty frame when it will send no
// more. A link that closes before that is a broken connection.
//
// The empty frame is why there are frames at all. Firecracker's vsock can't pass
// on a half-closed connection: it tells the host nothing when the guest shuts
// down its writing, and closes both directions when the host does.
//
// Nothing waits for more data: what one read returns goes out with one write.
package servicelink

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

const (
	headerSize = 4
	// bufferSize is for one direction of one connection, and more than a guest
	// can make the node hold for it.
	bufferSize = 16 << 10
	// maxFrame is far over what either side sends.
	maxFrame = 1 << 20
	// maxName is the longest name of a service that ReadName takes.
	maxName = 64
)

var errFrame = errors.New("servicelink: malformed frame")

// WriteName begins a link to the service name.
func WriteName(link io.Writer, name string) error {
	if name == "" || len(name) > maxName {
		return fmt.Errorf("servicelink: a name has 1 to %d bytes", maxName)
	}
	b := binary.BigEndian.AppendUint32(nil, uint32(len(name)))
	_, err := link.Write(append(b, name...))
	return err
}

// ReadName reads what WriteName wrote, and no byte more. It waits for at most
// limit.
func ReadName(link net.Conn, limit time.Duration) (string, error) {
	if err := link.SetReadDeadline(time.Now().Add(limit)); err != nil {
		return "", err
	}
	var h [headerSize]byte
	if _, err := io.ReadFull(link, h[:]); err != nil {
		return "", err
	}
	n := binary.BigEndian.Uint32(h[:])
	if n == 0 || n > maxName {
		return "", errFrame
	}
	name := make([]byte, n)
	if _, err := io.ReadFull(link, name); err != nil {
		return "", err
	}
	return string(name), link.SetReadDeadline(time.Time{})
}

// Join passes everything between a program's connection and a link, until both
// directions have ended or one breaks, and closes both. It returns nil when both
// ended in order.
func Join(app, link net.Conn) error {
	var once sync.Once
	var first error
	end := func(err error) {
		once.Do(func() {
			first = err
			if tc, ok := app.(*net.TCPConn); ok && err != nil {
				_ = tc.SetLinger(0) // the program sees a reset, not an end
			}
			app.Close()
			link.Close()
		})
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := pack(link, app); err != nil {
			end(err)
		}
	}()
	if err := unpack(app, link); err != nil {
		end(err)
	}
	<-done
	end(nil)
	return first
}

// pack sends what the program says as frames.
func pack(link io.Writer, app io.Reader) error {
	buf := make([]byte, headerSize+bufferSize)
	for {
		n, err := app.Read(buf[headerSize:])
		if n > 0 {
			binary.BigEndian.PutUint32(buf, uint32(n))
			if _, err := link.Write(buf[:headerSize+n]); err != nil {
				return err
			}
		}
		if err == io.EOF {
			clear(buf[:headerSize])
			_, err = link.Write(buf[:headerSize])
			return err
		}
		if err != nil {
			return err
		}
	}
}

// unpack gives the program what the frames have, as it comes: also the part of
// a frame that is there already.
func unpack(app net.Conn, link io.Reader) error {
	buf := make([]byte, headerSize+bufferSize)
	var (
		head [headerSize]byte
		have int // of head
		left int // of the data of this frame
	)
	for {
		n, err := link.Read(buf)
		// The data is moved over the headers, for one write.
		out, ended := 0, false
		for in := buf[:n]; len(in) > 0; {
			if ended {
				return errFrame
			}
			if left > 0 {
				k := min(left, len(in))
				copy(buf[out:], in[:k])
				out, left, in = out+k, left-k, in[k:]
				continue
			}
			k := copy(head[have:], in)
			have, in = have+k, in[k:]
			if have < headerSize {
				break
			}
			have = 0
			size := binary.BigEndian.Uint32(head[:])
			if size > maxFrame {
				return errFrame
			}
			left, ended = int(size), size == 0
		}
		if out > 0 {
			if _, err := app.Write(buf[:out]); err != nil {
				return err
			}
		}
		if ended {
			if cw, ok := app.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite() // it may be gone, which the other direction sees
			}
			return nil
		}
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		if err != nil {
			return err
		}
	}
}
