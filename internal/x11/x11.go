// Package x11 is as much of an X11 client as it takes to see a screen and to
// use its mouse and keyboard: the core protocol over a Unix socket, and the
// XTEST extension for the input. The guest-agent uses it in place of programs
// a template may not have, which would also need quoting and files.
package x11

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// SocketDir is where X servers have their sockets.
const SocketDir = "/tmp/.X11-unix"

const (
	// roundTrip bounds one exchange with the server.
	roundTrip = 10 * time.Second
	// maxReply bounds what a server may answer: a screen of 8K.
	maxReply = 7680*4320*4 + 1024
)

// The requests used here.
const (
	opQueryPointer          = 38
	opGetInputFocus         = 43
	opGetImage              = 73
	opQueryExtension        = 98
	opChangeKeyboardMapping = 100
	opGetKeyboardMapping    = 101
	xtestFakeInput          = 2
)

// Events XTEST can make.
const (
	keyPress      = 2
	keyRelease    = 3
	buttonPress   = 4
	buttonRelease = 5
	motionNotify  = 6
)

// lockMask is Caps Lock in the state of the keyboard.
const lockMask = 1 << 1

var le = binary.LittleEndian

// Conn is a connection to an X server. It is for one goroutine at a time.
type Conn struct {
	c     net.Conn
	xtest byte // major opcode, 0 before the first input

	ids           uint32 // the first this client may give to a window: only the tests do
	root          uint32
	width, height int
	depth         byte
	bpp           byte // bits per pixel of depth
	bigEndian     bool // of images
	masks         [3]uint32
	minKey        byte
	maxKey        byte
}

// Number returns the number of a display of this machine: 1 for ":1" or
// ":1.0".
func Number(display string) (int, error) {
	s, ok := strings.CutPrefix(display, ":")
	s, screen, dotted := strings.Cut(s, ".")
	n, err := strconv.ParseUint(s, 10, 16)
	if !ok || err != nil || dotted && screen != "0" {
		return 0, fmt.Errorf("DISPLAY %q is not one of this machine, like \":1\"", display)
	}
	return int(n), nil
}

// Displays lists the displays with a socket in dir: first, if it is there, and
// the others by number. A server that was killed leaves its socket behind.
func Displays(dir string, first int) []int {
	entries, _ := os.ReadDir(dir)
	var out []int
	for _, e := range entries {
		if s, ok := strings.CutPrefix(e.Name(), "X"); ok {
			if n, err := strconv.ParseUint(s, 10, 16); err == nil {
				out = append(out, int(n))
			}
		}
	}
	slices.SortFunc(out, func(a, b int) int {
		switch {
		case a == b:
			return 0
		case a == first || b != first && a < b:
			return -1
		}
		return 1
	})
	return out
}

// Dial connects to display n with its socket in dir. It has no password to
// give: the server has to trust the users of its machine.
func Dial(ctx context.Context, dir string, n int) (*Conn, error) {
	var d net.Dialer
	ctx, cancel := context.WithTimeout(ctx, roundTrip)
	defer cancel()
	nc, err := d.DialContext(ctx, "unix", filepath.Join(dir, "X"+strconv.Itoa(n)))
	if err != nil {
		return nil, err
	}
	c := &Conn{c: nc}
	if err := c.setup(); err != nil {
		nc.Close()
		return nil, fmt.Errorf("X server :%d: %w", n, err)
	}
	return c, nil
}

// Close ends the connection.
func (c *Conn) Close() error { return c.c.Close() }

// Size is the size of the screen in pixels, as of Dial.
func (c *Conn) Size() (width, height int) { return c.width, c.height }

func (c *Conn) setup() error {
	_ = c.c.SetDeadline(time.Now().Add(roundTrip))
	hello := make([]byte, 12)
	hello[0] = 'l' // little endian
	le.PutUint16(hello[2:], 11)
	if _, err := c.c.Write(hello); err != nil {
		return err
	}
	var h [8]byte
	if _, err := io.ReadFull(c.c, h[:]); err != nil {
		return err
	}
	b := make([]byte, 4*int(le.Uint16(h[6:])))
	if _, err := io.ReadFull(c.c, b); err != nil {
		return err
	}
	if h[0] != 1 {
		return fmt.Errorf("refused: %s", strings.TrimSpace(string(b[:min(len(b), int(h[1]))])))
	}
	return c.parseSetup(b)
}

var errSetup = errors.New("bad connection setup")

func (c *Conn) parseSetup(b []byte) error {
	if len(b) < 32 {
		return errSetup
	}
	c.ids = le.Uint32(b[4:])
	vendor, screens, formats := int(le.Uint16(b[16:])), b[20], int(b[21])
	c.bigEndian, c.minKey, c.maxKey = b[22] != 0, b[26], b[27]
	at := 32 + pad(vendor)
	rest := at + 8*formats
	if screens == 0 || c.minKey < 8 || c.maxKey < c.minKey || len(b) < rest+40 {
		return errSetup
	}
	root := b[rest:]
	c.root = le.Uint32(root)
	c.width, c.height = int(le.Uint16(root[20:])), int(le.Uint16(root[22:]))
	visual, depths := le.Uint32(root[32:]), int(root[39])
	c.depth = root[38]
	for ; formats > 0; formats, at = formats-1, at+8 {
		if b[at] == c.depth {
			c.bpp = b[at+1]
		}
	}
	for b = root[40:]; depths > 0; depths-- {
		if len(b) < 8 {
			return errSetup
		}
		n := int(le.Uint16(b[2:]))
		if b = b[8:]; len(b) < 24*n {
			return errSetup
		}
		for ; n > 0; n, b = n-1, b[24:] {
			if le.Uint32(b) == visual {
				c.masks = [3]uint32{le.Uint32(b[8:]), le.Uint32(b[12:]), le.Uint32(b[16:])}
			}
		}
	}
	return nil
}

func pad(n int) int { return (n + 3) &^ 3 }

// send writes a request; body is what follows its 4 byte header.
func (c *Conn) send(op, data byte, body []byte) error {
	b := make([]byte, 4, 4+pad(len(body)))
	b = append(b, body...)
	b = b[:cap(b)]
	b[0], b[1] = op, data
	le.PutUint16(b[2:], uint16(len(b)/4))
	_ = c.c.SetDeadline(time.Now().Add(roundTrip))
	_, err := c.c.Write(b)
	return err
}

// ask is send for a request with an answer: its first 32 bytes, and the rest.
// The error of an earlier request that has none comes out here too.
func (c *Conn) ask(op, data byte, body []byte) (head [32]byte, rest []byte, err error) {
	if err = c.send(op, data, body); err != nil {
		return
	}
	for {
		if _, err = io.ReadFull(c.c, head[:]); err != nil {
			return
		}
		switch head[0] {
		case 0:
			err = fmt.Errorf("X error %d for request %d.%d", head[1], head[10], le.Uint16(head[8:]))
			return
		case 1:
			n := 4 * int64(le.Uint32(head[4:]))
			if n > maxReply {
				err = errors.New("the X server's answer is too large")
				return
			}
			rest = make([]byte, n)
			_, err = io.ReadFull(c.c, rest)
			return
		}
		// An event: every client is told of a new keyboard mapping.
	}
}

// Sync waits until the server has done everything asked so far.
func (c *Conn) Sync() error {
	_, _, err := c.ask(opGetInputFocus, 0, nil)
	return err
}

// Pointer returns where the mouse is.
func (c *Conn) Pointer() (x, y int, err error) {
	x, y, _, err = c.pointer()
	return x, y, err
}

func (c *Conn) pointer() (x, y int, state uint16, err error) {
	h, _, err := c.ask(opQueryPointer, 0, le.AppendUint32(nil, c.root))
	return int(int16(le.Uint16(h[16:]))), int(int16(le.Uint16(h[18:]))), le.Uint16(h[24:]), err
}

// Screenshot returns the whole screen, without the mouse pointer.
func (c *Conn) Screenshot() (*image.RGBA, error) {
	if c.bpp != 32 || c.bigEndian || c.masks[1] != 0xff00 ||
		!(c.masks[0] == 0xff0000 && c.masks[2] == 0xff || c.masks[0] == 0xff && c.masks[2] == 0xff0000) {
		return nil, fmt.Errorf("screens with a depth of %d (%d bits per pixel) are not supported, only 24", c.depth, c.bpp)
	}
	body := le.AppendUint32(nil, c.root)
	body = le.AppendUint32(body, 0) // x, y
	body = le.AppendUint16(body, uint16(c.width))
	body = le.AppendUint16(body, uint16(c.height))
	body = le.AppendUint32(body, 0xffffffff)
	const zPixmap = 2
	_, pix, err := c.ask(opGetImage, zPixmap, body)
	if err != nil {
		return nil, err
	}
	if len(pix) < 4*c.width*c.height {
		return nil, errors.New("the X server sent less than the screen")
	}
	pix = pix[:4*c.width*c.height]
	swap := c.masks[0] == 0xff0000
	for i := 0; i < len(pix); i += 4 {
		if swap {
			pix[i], pix[i+2] = pix[i+2], pix[i]
		}
		pix[i+3] = 0xff
	}
	return &image.RGBA{Pix: pix, Stride: 4 * c.width, Rect: image.Rect(0, 0, c.width, c.height)}, nil
}

// ---- input ----

// fake makes the server act as if the event came from a device.
func (c *Conn) fake(event, detail byte, x, y int) error {
	if c.xtest == 0 {
		const name = "XTEST"
		h, _, err := c.ask(opQueryExtension, 0, append([]byte{byte(len(name)), 0, 0, 0}, name...))
		if err != nil {
			return err
		}
		if h[8] == 0 {
			return errors.New("the X server has no XTEST extension, which mouse and keyboard need")
		}
		c.xtest = h[9]
	}
	b := make([]byte, 32)
	b[0], b[1] = event, detail
	le.PutUint32(b[8:], c.root)
	le.PutUint16(b[20:], uint16(x))
	le.PutUint16(b[22:], uint16(y))
	return c.send(c.xtest, xtestFakeInput, b)
}

// Move puts the mouse at x, y.
func (c *Conn) Move(x, y int) error { return c.fake(motionNotify, 0, x, y) }

// Button presses or releases a mouse button: 1 left, 2 middle, 3 right, and a
// step of the wheel 4 up, 5 down, 6 left, 7 right.
func (c *Conn) Button(n byte, down bool) error {
	if down {
		return c.fake(buttonPress, n, 0, 0)
	}
	return c.fake(buttonRelease, n, 0, 0)
}

func (c *Conn) key(code byte, down bool) error {
	if down {
		return c.fake(keyPress, code, 0, 0)
	}
	return c.fake(keyRelease, code, 0, 0)
}
