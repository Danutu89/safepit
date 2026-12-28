package x11

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The numbers X has for keys that are not a character (keysymdef.h).
const (
	symReturn   = 0xff0d
	symTab      = 0xff09
	symShift    = 0xffe1
	symCapsLock = 0xffe5
)

var keyNames = map[string]uint32{
	"ctrl": 0xffe3, "control": 0xffe3, "shift": symShift, "alt": 0xffe9, "option": 0xffe9,
	"super": 0xffeb, "meta": 0xffeb, "cmd": 0xffeb, "win": 0xffeb,
	"enter": symReturn, "return": symReturn, "tab": symTab, "esc": 0xff1b, "escape": 0xff1b,
	"space": ' ', "backspace": 0xff08, "delete": 0xffff, "del": 0xffff, "insert": 0xff63,
	"home": 0xff50, "end": 0xff57, "pageup": 0xff55, "page_up": 0xff55, "pagedown": 0xff56, "page_down": 0xff56,
	"left": 0xff51, "up": 0xff52, "right": 0xff53, "down": 0xff54,
	"capslock": symCapsLock, "caps_lock": symCapsLock, "printscreen": 0xff61, "menu": 0xff67,
}

const (
	// keyEvery is the time between two characters: an app that is asked for
	// more drops some.
	keyEvery = 10 * time.Millisecond
	// keymapWait is what an app needs to read its keys, before and after the
	// keyboard changes under it.
	keymapWait = 200 * time.Millisecond
)

// Keysym returns the number of a key by its name (any case) or by the one
// character on it.
func Keysym(name string) (uint32, error) {
	if s, ok := keyNames[strings.ToLower(name)]; ok {
		return s, nil
	}
	if r, n := utf8.DecodeRuneInString(name); n > 0 && n == len(name) {
		return runeSym(r)
	}
	var f uint32
	if n, _ := fmt.Sscanf(strings.ToLower(name), "f%d", &f); n == 1 && f >= 1 && f <= 24 && strings.EqualFold(name, fmt.Sprintf("f%d", f)) {
		return 0xffbe + f - 1, nil
	}
	return 0, fmt.Errorf("unknown key %q: use one character, or a name like ctrl, shift, alt, super, enter, tab, escape, backspace, delete, up, pagedown, f5", name)
}

func runeSym(r rune) (uint32, error) {
	switch {
	case r == '\n' || r == '\r':
		return symReturn, nil
	case r == '\t':
		return symTab, nil
	case r == utf8.RuneError || unicode.IsControl(r):
		return 0, fmt.Errorf("character %U can't be typed", r)
	case r < 0x100:
		return uint32(r), nil
	}
	return 0x01000000 | uint32(r), nil
}

// CheckText says whether Type can type s.
func CheckText(s string) error {
	for _, r := range s {
		if _, err := runeSym(r); err != nil {
			return err
		}
	}
	return nil
}

// stroke is how to get a keysym: a key, with Shift or without.
type stroke struct {
	code  byte
	shift bool
}

// keymap is what the keys of the keyboard give.
type keymap struct {
	strokes map[uint32]stroke
	spare   []byte // keys that give nothing
}

func (c *Conn) keymap() (keymap, error) {
	count := int(c.maxKey) - int(c.minKey) + 1
	h, b, err := c.ask(opGetKeyboardMapping, 0, []byte{c.minKey, byte(count), 0, 0})
	if err != nil {
		return keymap{}, err
	}
	per := int(h[1])
	if per == 0 || len(b) < 4*per*count {
		return keymap{}, errors.New("bad keyboard mapping")
	}
	m := keymap{strokes: map[uint32]stroke{}}
	add := func(sym uint32, s stroke) {
		if _, ok := m.strokes[sym]; !ok && sym != 0 {
			m.strokes[sym] = s
		}
	}
	// The keys that need no Shift first: a sign may be on both kinds.
	for pass := range 2 {
		for i := range count {
			code, row := c.minKey+byte(i), b[4*per*i:4*per*(i+1)]
			plain, shifted := le.Uint32(row), uint32(0)
			if per > 1 {
				shifted = le.Uint32(row[4:])
			}
			if shifted == 0 && plain >= 'a' && plain <= 'z' {
				shifted = plain - 'a' + 'A' // the protocol leaves it out
			}
			switch {
			case pass == 0:
				add(plain, stroke{code: code})
				if !slices.ContainsFunc(row, func(x byte) bool { return x != 0 }) {
					m.spare = append(m.spare, code)
				}
			default:
				add(shifted, stroke{code: code, shift: true})
			}
		}
	}
	return m, nil
}

// assign makes the keys give the keysyms, 0 for nothing.
func (c *Conn) assign(codes []byte, syms []uint32) error {
	for i, code := range codes {
		// With and without Shift.
		b := le.AppendUint32(le.AppendUint32([]byte{code, 2, 0, 0}, syms[i]), syms[i])
		if err := c.send(opChangeKeyboardMapping, 1, b); err != nil {
			return err
		}
	}
	return c.Sync()
}

// withKeys runs do with every keysym of syms on some key: one the keyboard
// doesn't have is put on a spare key, and stays there until apps had the time
// to read it.
func (c *Conn) withKeys(m keymap, syms []uint32, do func() error) (err error) {
	var missing []uint32
	for _, s := range syms {
		if _, ok := m.strokes[s]; !ok && !slices.Contains(missing, s) {
			missing = append(missing, s)
		}
	}
	if len(missing) == 0 {
		return do()
	}
	if len(missing) > len(m.spare) {
		return errors.New("the keyboard has no spare keys for these characters")
	}
	codes := m.spare[:len(missing)]
	defer func() {
		time.Sleep(keymapWait)
		if e := c.assign(codes, make([]uint32, len(codes))); err == nil {
			err = e
		}
		for _, s := range missing {
			delete(m.strokes, s)
		}
	}()
	if err := c.assign(codes, missing); err != nil {
		return err
	}
	for i, s := range missing {
		m.strokes[s] = stroke{code: codes[i]}
	}
	time.Sleep(keymapWait)
	return do()
}

// Press presses the keys together, in their order, and lets go of them.
func (c *Conn) Press(syms []uint32) error {
	m, err := c.keymap()
	if err != nil {
		return err
	}
	if len(syms) > 1 && !slices.Contains(syms, symShift) {
		// "ctrl", "L" is the key L, not Shift too.
		syms = slices.Clone(syms)
		for i, s := range syms {
			if s >= 'A' && s <= 'Z' {
				syms[i] = s - 'A' + 'a'
			}
		}
	}
	return c.withKeys(m, syms, func() (err error) {
		var codes []byte
		for _, s := range syms {
			k := m.strokes[s]
			if shift := m.strokes[symShift].code; k.shift && !slices.Contains(codes, shift) {
				codes = append(codes, shift)
			}
			if !slices.Contains(codes, k.code) {
				codes = append(codes, k.code)
			}
		}
		// Whatever happens, no key stays down.
		down := 0
		defer func() {
			for _, code := range slices.Backward(codes[:down]) {
				if e := c.key(code, false); err == nil {
					err = e
				}
			}
			if err == nil {
				err = c.Sync()
			}
		}()
		for _, code := range codes {
			down++
			if err := c.key(code, true); err != nil {
				return err
			}
		}
		return c.Sync()
	})
}

// Type types text into the window that has the focus; a line break is Return.
// Once ctx ends it stops, between two characters.
func (c *Conn) Type(ctx context.Context, text string) (err error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	syms := make([]uint32, 0, len(text))
	for _, r := range text {
		s, err := runeSym(r)
		if err != nil {
			return err
		}
		syms = append(syms, s)
	}
	m, err := c.keymap()
	if err != nil {
		return err
	}
	_, _, state, err := c.pointer()
	if err != nil {
		return err
	}
	if caps, ok := m.strokes[symCapsLock]; ok && state&lockMask != 0 {
		tap := func() error { return errors.Join(c.key(caps.code, true), c.key(caps.code, false), c.Sync()) }
		if err := tap(); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, tap()) }()
	}
	for len(syms) > 0 {
		// As far as the spare keys go.
		n, extra := 0, map[uint32]bool{}
		for ; n < len(syms); n++ {
			if _, ok := m.strokes[syms[n]]; !ok && !extra[syms[n]] {
				if len(extra) == len(m.spare) {
					break
				}
				extra[syms[n]] = true
			}
		}
		if n == 0 {
			return errors.New("the keyboard has no spare keys for these characters")
		}
		err := c.withKeys(m, syms[:n], func() error {
			for _, s := range syms[:n] {
				if err := c.stroke(m, m.strokes[s]); err != nil {
					return err
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(keyEvery):
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		syms = syms[n:]
	}
	return c.Sync()
}

func (c *Conn) stroke(m keymap, k stroke) error {
	shift := m.strokes[symShift].code
	var err error
	if k.shift {
		err = c.key(shift, true)
	}
	err = errors.Join(err, c.key(k.code, true), c.key(k.code, false))
	if k.shift {
		err = errors.Join(err, c.key(shift, false))
	}
	return err
}
