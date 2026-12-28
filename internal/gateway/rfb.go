package gateway

import (
	"encoding/binary"
	"errors"
	"slices"
)

// viewFilter lets through what a VNC client needs to say to see a screen, and
// nothing that uses it. It reads the client's side of the RFB protocol (RFC
// 6143) and builds the stream for the server out of whole messages it knows.
// So a client can't slip in a key by lying about a length: the server only ever
// gets complete messages of the kinds in message.
type viewFilter struct {
	stage int
	buf   []byte // the start of a message whose rest has not arrived
	skip  int64  // bytes to drop: the rest of a message that isn't let through
}

const (
	rfbVersion = iota
	rfbSecurity
	rfbInit
	rfbMessages
)

const (
	// rfb38 is the only version let through: in 3.3 the server chooses the
	// security type, and what follows would mean something else.
	rfb38 = "RFB 003.008\n"
	// rfbNone is security type "None", that of the desktops of the templates.
	// The others go on with an exchange of their own.
	rfbNone = 1
	// maxEncodings bounds SetEncodings; clients send about 30.
	maxEncodings = 1024
	// maxFence is the most a fence may carry, by the protocol.
	maxFence = 64
)

var (
	errRFBVersion  = errors.New("only RFB 3.8 is supported")
	errRFBSecurity = errors.New("only a desktop without a VNC password can be viewed")
	errRFBMessage  = errors.New("not a message of a viewer")
)

// inputEncodings are the pseudo-encodings with which a client offers more ways
// of input, or asks for the clipboard and the size of the desktop. A viewer
// doesn't offer them, so an honest client doesn't try either.
var inputEncodings = []int32{
	-258,        // QEMU extended key event
	-259,        // QEMU audio
	-305,        // gii
	-308,        // extended desktop size
	-309,        // xvp: shutdown and reboot
	-316,        // extended mouse buttons
	-1063131698, // 0xC0A1E5CE, extended clipboard
}

// pass takes the next bytes of the client and returns those for the server.
func (f *viewFilter) pass(p []byte) (out []byte, err error) {
	f.buf = append(f.buf, p...)
	for {
		if f.skip > 0 {
			n := min(f.skip, int64(len(f.buf)))
			f.buf, f.skip = f.buf[n:], f.skip-n
		}
		if len(f.buf) == 0 {
			f.buf = nil // not the array of the last large message
			return out, nil
		}
		n, send, err := f.message()
		if err != nil {
			return out, err
		}
		if n == 0 { // not whole yet
			f.buf = slices.Clone(f.buf)
			return out, nil
		}
		out = append(out, send...)
		f.buf = f.buf[n:]
	}
}

// message looks at the start of buf: how long the message there is, 0 if that
// takes more bytes, and what the server gets of it.
func (f *viewFilter) message() (n int, send []byte, err error) {
	b := f.buf
	whole := func(n int) (int, []byte, error) {
		if len(b) < n {
			return 0, nil, nil
		}
		return n, b[:n], nil
	}
	drop := func(n int) (int, []byte, error) {
		n, _, err := whole(n)
		return n, nil, err
	}
	switch f.stage {
	case rfbVersion:
		k := min(len(b), len(rfb38))
		if string(b[:k]) != rfb38[:k] {
			return 0, nil, errRFBVersion
		}
		if k == len(rfb38) {
			f.stage = rfbSecurity
		}
		return whole(len(rfb38))
	case rfbSecurity:
		if b[0] != rfbNone {
			return 0, nil, errRFBSecurity
		}
		f.stage = rfbInit
		return whole(1)
	case rfbInit:
		f.stage = rfbMessages
		return 1, []byte{1}, nil // shared: a viewer must not throw the others out
	}

	switch b[0] {
	case 0: // SetPixelFormat
		return whole(20)
	case 2: // SetEncodings
		if len(b) < 4 {
			return 0, nil, nil
		}
		count := int(binary.BigEndian.Uint16(b[2:]))
		if count > maxEncodings {
			return 0, nil, errRFBMessage
		}
		n := 4 + 4*count
		if len(b) < n {
			return 0, nil, nil
		}
		send = append(send, b[:4]...)
		for e := b[4:n]; len(e) > 0; e = e[4:] {
			if !slices.Contains(inputEncodings, int32(binary.BigEndian.Uint32(e))) {
				send = append(send, e[:4]...)
			}
		}
		binary.BigEndian.PutUint16(send[2:], uint16(len(send)/4-1))
		return n, send, nil
	case 3: // FramebufferUpdateRequest
		return whole(10)
	case 150: // EnableContinuousUpdates
		return whole(10)
	case 248: // ClientFence
		if len(b) < 9 {
			return 0, nil, nil
		}
		if b[8] > maxFence {
			return 0, nil, errRFBMessage
		}
		return whole(9 + int(b[8]))

	case 4: // KeyEvent
		return drop(8)
	case 5: // PointerEvent
		return drop(6)
	case 6: // ClientCutText
		if len(b) < 8 {
			return 0, nil, nil
		}
		size := int64(int32(binary.BigEndian.Uint32(b[4:])))
		f.skip = max(size, -size) // negative in the extended clipboard
		return 8, nil, nil
	case 250: // xvp
		return drop(4)
	case 251: // SetDesktopSize
		if len(b) < 8 {
			return 0, nil, nil
		}
		return drop(8 + 16*int(b[6]))
	case 255: // QEMU
		if len(b) < 2 {
			return 0, nil, nil
		}
		if b[1] == 0 { // extended key event
			return drop(12)
		}
	}
	return 0, nil, errRFBMessage
}
