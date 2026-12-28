package x11

import (
	"context"
	"errors"
	"image/color"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/x11/x11test"
)

func dial(t *testing.T, n int) *Conn {
	t.Helper()
	c, err := Dial(t.Context(), SocketDir, n)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func eachServer(t *testing.T, test func(t *testing.T, n int)) {
	for _, program := range []string{"Xvnc", "Xvfb"} {
		t.Run(program, func(t *testing.T) { test(t, x11test.Start(t, program)) })
	}
}

// app is a program with a window over the whole screen, which has the focus.
type app struct {
	win  *Conn
	keys *Conn // to ask for the keyboard, as win waits for events
	m    map[byte][2]uint32
}

const background = 0x123456

func newApp(t *testing.T, n int) *app {
	t.Helper()
	a := &app{win: dial(t, n), keys: dial(t, n)}
	id := a.win.ids
	create := le.AppendUint32(le.AppendUint32(nil, id), a.win.root)
	for _, v := range []uint16{0, 0, 640, 480, 0, 1} { // x, y, size, border, InputOutput
		create = le.AppendUint16(create, v)
	}
	const (
		backPixel, eventMask           = 1 << 1, 1 << 11
		keyDown, buttonDown, buttonUp  = 1 << 0, 1 << 2, 1 << 3
		createWindow, mapWindow, focus = 1, 8, 42
	)
	for _, v := range []uint32{0, backPixel | eventMask, background, keyDown | buttonDown | buttonUp} {
		create = le.AppendUint32(create, v)
	}
	for _, err := range []error{
		a.win.send(createWindow, 0, create),
		a.win.send(mapWindow, 0, le.AppendUint32(nil, id)),
		a.win.send(focus, 0, le.AppendUint32(le.AppendUint32(nil, id), 0)),
		a.win.Sync(),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	a.readKeys(t)
	return a
}

func (a *app) readKeys(t *testing.T) {
	count := a.keys.maxKey - a.keys.minKey + 1
	h, b, err := a.keys.ask(opGetKeyboardMapping, 0, []byte{a.keys.minKey, count, 0, 0})
	if err != nil {
		t.Fatal(err)
	}
	a.m = map[byte][2]uint32{}
	for i := range int(count) {
		row := b[4*int(h[1])*i:]
		a.m[a.keys.minKey+byte(i)] = [2]uint32{le.Uint32(row), le.Uint32(row[4:])}
	}
}

type event struct {
	kind  byte // keyPress, buttonPress or buttonRelease
	what  uint32
	state uint16
	x, y  int
}

// next returns the next event; for a key what it gives, as an app sees it.
func (a *app) next(t *testing.T) event {
	t.Helper()
	const mappingNotify = 34
	for {
		_ = a.win.c.SetReadDeadline(time.Now().Add(10 * time.Second))
		var b [32]byte
		if _, err := io.ReadFull(a.win.c, b[:]); err != nil {
			t.Fatalf("no event: %v", err)
		}
		e := event{kind: b[0] & 0x7f, state: le.Uint16(b[28:]), x: int(le.Uint16(b[24:])), y: int(le.Uint16(b[26:]))}
		switch e.kind {
		case mappingNotify:
			a.readKeys(t)
		case keyPress:
			sym := a.m[b[1]]
			e.what = sym[0]
			if e.state&1 != 0 {
				if e.what = sym[1]; e.what == 0 {
					e.what = sym[0] - 'a' + 'A'
				}
			}
			if e.what == symShift {
				continue
			}
			return e
		case buttonPress, buttonRelease:
			e.what = uint32(b[1])
			return e
		}
	}
}

func (a *app) text(t *testing.T, n int) string {
	t.Helper()
	var b strings.Builder
	for range n {
		switch s := a.next(t).what; {
		case s == symReturn:
			b.WriteByte('\n')
		case s == symTab:
			b.WriteByte('\t')
		default:
			b.WriteRune(rune(s &^ 0x01000000))
		}
	}
	return b.String()
}

func TestScreenshot(t *testing.T) {
	eachServer(t, func(t *testing.T, n int) {
		newApp(t, n)
		c := dial(t, n)
		img, err := c.Screenshot()
		if err != nil {
			t.Fatal(err)
		}
		if w, h := c.Size(); w != 640 || h != 480 || img.Bounds().Dx() != w || img.Bounds().Dy() != h {
			t.Fatalf("a screen of %dx%d, a picture of %v", w, h, img.Bounds())
		}
		if got := img.At(600, 400); got != (color.RGBA{0x12, 0x34, 0x56, 0xff}) {
			t.Fatalf("the window is %v", got)
		}
	})
}

func TestMouse(t *testing.T) {
	eachServer(t, func(t *testing.T, n int) {
		a, c := newApp(t, n), dial(t, n)
		if err := errors.Join(c.Move(321, 123), c.Button(3, true), c.Button(3, false), c.Sync()); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []byte{buttonPress, buttonRelease} {
			if e := a.next(t); e.kind != kind || e.what != 3 || e.x != 321 || e.y != 123 {
				t.Fatalf("got %+v, want event %d of button 3", e, kind)
			}
		}
		if x, y, err := c.Pointer(); x != 321 || y != 123 || err != nil {
			t.Fatalf("the mouse is at %d,%d %v", x, y, err)
		}
	})
}

func TestType(t *testing.T) {
	eachServer(t, func(t *testing.T, n int) {
		a, c := newApp(t, n), dial(t, n)
		before, err := c.keymap()
		if err != nil {
			t.Fatal(err)
		}
		// More characters outside the keyboard than it has spare keys.
		var many strings.Builder
		for i := range len(before.spare) + 5 {
			many.WriteRune(rune('\u4e00' + i))
		}
		for _, text := range []string{
			`echo "it's $HOME" 'a\b' | tee; --x` + "`id`",
			"Ană, țară: 日本 😀 ñ\n\tend",
			many.String(),
		} {
			typed := make(chan error, 1)
			go func() { typed <- c.Type(t.Context(), text) }()
			if got := a.text(t, len([]rune(text))); got != text {
				t.Errorf("typed %q, want %q", got, text)
			}
			if err := <-typed; err != nil {
				t.Fatal(err)
			}
		}
		after, err := c.keymap()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(before.spare, after.spare) {
			t.Errorf("spare keys before %v, after %v", before.spare, after.spare)
		}
	})
}

// Caps Lock doesn't change what is typed, and is on again afterwards.
func TestTypeWithCapsLock(t *testing.T) {
	eachServer(t, func(t *testing.T, n int) {
		a, c := newApp(t, n), dial(t, n)
		if err := c.Press([]uint32{symCapsLock}); err != nil {
			t.Fatal(err)
		}
		a.next(t)
		if err := c.Type(t.Context(), "aB"); err != nil {
			t.Fatal(err)
		}
		for _, want := range []uint32{symCapsLock, 'a', 'B', symCapsLock} {
			if e := a.next(t); e.what != want || want < 0x100 && e.state&lockMask != 0 {
				t.Fatalf("got %#x with state %#x, want %#x", e.what, e.state, want)
			}
		}
		if _, _, state, err := c.pointer(); state&lockMask == 0 || err != nil {
			t.Fatalf("Caps Lock is off: %#x %v", state, err)
		}
	})
}

func TestPress(t *testing.T) {
	eachServer(t, func(t *testing.T, n int) {
		a, c := newApp(t, n), dial(t, n)
		const shift, control, alt = 1, 4, 8
		for _, tc := range []struct {
			keys  []string
			want  uint32
			state uint16
		}{
			{[]string{"Enter"}, symReturn, 0},
			{[]string{"ctrl", "l"}, 'l', control},
			{[]string{"CTRL", "L"}, 'l', control},
			{[]string{"ctrl", "shift", "T"}, 'T', control | shift},
			{[]string{"alt", "F5"}, 0xffc2, alt},
			{[]string{"+"}, '+', shift},
			{[]string{"ă"}, 0x01000103, 0},
		} {
			syms := make([]uint32, len(tc.keys))
			for i, k := range tc.keys {
				var err error
				if syms[i], err = Keysym(k); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 1)
			go func() { done <- c.Press(syms) }()
			e := a.next(t)
			for e.what == 0xffe3 || e.what == 0xffe9 { // the modifiers themselves
				e = a.next(t)
			}
			if e.what != tc.want || e.state&(shift|control|alt) != tc.state {
				t.Errorf("%v gave %#x with state %#x, want %#x with %#x", tc.keys, e.what, e.state, tc.want, tc.state)
			}
			if err := <-done; err != nil {
				t.Fatalf("%v: %v", tc.keys, err)
			}
			if _, _, state, err := c.pointer(); state != 0 || err != nil {
				t.Fatalf("%v left keys down: state %#x %v", tc.keys, state, err)
			}
		}
	})
}

// A client that leaves stops the typing, and takes its characters off the
// keyboard.
func TestTypeStops(t *testing.T) {
	eachServer(t, func(t *testing.T, n int) {
		a, c := newApp(t, n), dial(t, n)
		before, _ := c.keymap()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- c.Type(ctx, strings.Repeat("ș", 3000)) }()
		a.next(t)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("Type returned %v", err)
		}
		if after, _ := c.keymap(); !slices.Equal(before.spare, after.spare) {
			t.Errorf("spare keys before %v, after %v", before.spare, after.spare)
		}
	})
}

func TestKeysym(t *testing.T) {
	for name, want := range map[string]uint32{"a": 'a', "A": 'A', " ": ' ', "f1": 0xffbe, "F12": 0xffc9, "PageUp": 0xff55, "€": 0x010020ac, "é": 0xe9} {
		if got, err := Keysym(name); got != want || err != nil {
			t.Errorf("%q: %#x %v, want %#x", name, got, err, want)
		}
	}
	for _, name := range []string{"", "ctrl+l", "f0", "f25", "f5x", "\x00", "\xff", "ab"} {
		if s, err := Keysym(name); err == nil {
			t.Errorf("%q is %#x", name, s)
		}
	}
	if CheckText("ok\n\t✓") != nil || CheckText("\x1b[A") == nil || CheckText("\xff") == nil {
		t.Error("CheckText")
	}
}

func TestDisplays(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"X10", "X2", "X1", "X0", "Xa", "y"} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := Displays(dir, 1); !slices.Equal(got, []int{1, 0, 2, 10}) {
		t.Errorf("displays %v", got)
	}
	for display, want := range map[string]int{":1": 1, ":99.0": 99, "": -1, "1": -1, "host:1": -1, ":1.1": -1, ":-1": -1, ":1/../x": -1} {
		n, err := Number(display)
		if err != nil {
			n = -1
		}
		if n != want {
			t.Errorf("%q is %d, want %d", display, n, want)
		}
	}
}

// What answers on the socket is a program of the sandbox: nothing it says may
// bring the agent down.
func FuzzServer(f *testing.F) {
	setup := make([]byte, 8+32+8+40+8+24)
	setup[0] = 1
	le.PutUint16(setup[6:], uint16((len(setup)-8)/4))
	b := setup[8:]
	b[20], b[21], b[26], b[27] = 1, 1, 8, 9
	b[32], b[33] = 24, 32
	le.PutUint16(b[60:], 2)
	le.PutUint16(b[62:], 1)
	b[78], b[79] = 24, 1
	le.PutUint16(b[82:], 1)
	le.PutUint32(b[96:], 0xff0000)
	le.PutUint32(b[100:], 0xff00)
	le.PutUint32(b[104:], 0xff)
	reply := make([]byte, 40)
	reply[0], reply[1], reply[4] = 1, 1, 2
	f.Add(append(slices.Clone(setup), reply...))
	f.Add(setup[:20])
	f.Fuzz(func(t *testing.T, answer []byte) {
		client, server := net.Pipe()
		go io.Copy(io.Discard, server)
		go func() {
			_, _ = server.Write(answer)
			server.Close()
		}()
		c := &Conn{c: client}
		defer client.Close()
		if c.setup() != nil {
			return
		}
		_, _ = c.Screenshot()
		_, _ = c.keymap()
		_, _, _ = c.Pointer()
	})
}
