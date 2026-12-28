package gateway

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
)

const rfbHello = rfb38 + "\x01\x00" // version, no password, not shared

func rfbEncodings(list ...int32) []byte {
	b := []byte{2, 0, 0, byte(len(list))}
	for _, e := range list {
		b = binary.BigEndian.AppendUint32(b, uint32(e))
	}
	return b
}

var (
	rfbPixelFormat = append([]byte{0}, make([]byte, 19)...)
	rfbUpdate      = []byte{3, 1, 0, 0, 0, 0, 5, 160, 3, 132}
	rfbContinuous  = []byte{150, 1, 0, 0, 0, 0, 5, 160, 3, 132}
	rfbFence       = []byte{248, 0, 0, 0, 0, 0, 0, 1, 2, 'o', 'k'}

	rfbKey     = []byte{4, 1, 0, 0, 0, 0, 0, 'a'}
	rfbPointer = []byte{5, 1, 0, 10, 0, 20}
	rfbCut     = append([]byte{6, 0, 0, 0, 0, 0, 0, 5}, "paste"...)
	rfbCutExt  = append([]byte{6, 0, 0, 0, 0xff, 0xff, 0xff, 0xfb}, 0, 0, 0, 1, 'x') // -5
	rfbQEMUKey = []byte{255, 0, 0, 1, 0, 0, 0, 'a', 0, 0, 0, 30}
	rfbResize  = append([]byte{251, 0, 0, 10, 0, 10, 1, 0}, make([]byte, 16)...)
	rfbXVP     = []byte{250, 0, 1, 2}
)

func TestViewFilter(t *testing.T) {
	asked := rfbEncodings(7, -258, -308, 16, -316, -1063131698, -223, -309)
	// What a viewer says, with every kind of input in between.
	in := bytes.Join([][]byte{
		[]byte(rfbHello), rfbKey, rfbPixelFormat, asked, rfbPointer, rfbUpdate, rfbCut, rfbCutExt, rfbFence,
		rfbQEMUKey, rfbContinuous, rfbResize, rfbXVP, rfbKey, rfbUpdate, rfbPointer,
	}, nil)
	want := bytes.Join([][]byte{
		[]byte(rfb38 + "\x01\x01"), rfbPixelFormat, rfbEncodings(7, 16, -223), rfbUpdate, rfbFence, rfbContinuous, rfbUpdate,
	}, nil)
	for _, size := range []int{1, 3, 7, len(in)} {
		var f viewFilter
		var got []byte
		for piece := range slices.Chunk(in, size) {
			out, err := f.pass(piece)
			if err != nil {
				t.Fatalf("in pieces of %d: %v", size, err)
			}
			got = append(got, out...)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("in pieces of %d the server got\n%q, want\n%q", size, got, want)
		}
	}
}

func TestViewFilterRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     error
	}{
		{"an older version", "RFB 003.003\n", errRFBVersion},
		{"another protocol", "GET / HTTP/1.1\r\n", errRFBVersion},
		{"a password", rfb38 + "\x02", errRFBSecurity},
		{"an unknown message", rfbHello + "\x07", errRFBMessage},
		{"QEMU audio", rfbHello + "\xff\x01", errRFBMessage},
		{"gii", rfbHello + "\xfd", errRFBMessage},
		{"a fence with too much", rfbHello + "\xf8\x00\x00\x00\x00\x00\x00\x00\x41", errRFBMessage},
		{"too many encodings", rfbHello + "\x02\x00\xff\xff", errRFBMessage},
	} {
		var f viewFilter
		if _, err := f.pass([]byte(tc.in)); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
}

// Text for the clipboard is dropped as it comes, however long it says it is.
func TestViewFilterKeepsNothing(t *testing.T) {
	var f viewFilter
	if _, err := f.pass([]byte(rfbHello + "\x06\x00\x00\x00\x7f\xff\xff\xff")); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if out, err := f.pass(make([]byte, 1<<20)); len(out) > 0 || err != nil || len(f.buf) > 0 {
			t.Fatalf("%d bytes out, %d kept, %v", len(out), len(f.buf), err)
		}
	}
}

// Whatever a client sends and however it is cut, the server gets only whole
// messages that don't use the desktop.
func FuzzViewFilter(f *testing.F) {
	f.Add([]byte(rfbHello), bytes.Join([][]byte{rfbKey, rfbEncodings(7, -258), rfbUpdate, rfbCut, rfbFence}, nil), 5)
	f.Add([]byte(rfbHello), append(slices.Clone(rfbCutExt), rfbPointer...), 1)
	f.Add([]byte("RFB"), []byte{}, 2)
	f.Fuzz(func(t *testing.T, hello, rest []byte, size int) {
		in := append(slices.Clone(hello), rest...)
		var whole, cut viewFilter
		want, wantErr := whole.pass(slices.Clone(in))
		var got []byte
		var err error
		for piece := range slices.Chunk(in, max(1, size%64)) {
			var out []byte
			out, err = cut.pass(piece)
			got = append(got, out...)
			if err != nil {
				break
			}
		}
		if !bytes.Equal(got, want) || !errors.Is(err, wantErr) {
			t.Fatalf("whole: %q %v, in pieces: %q %v", want, wantErr, got, err)
		}
		b, ok := bytes.CutPrefix(got, []byte(rfb38+"\x01\x01"))
		if !ok {
			if !bytes.HasPrefix([]byte(rfb38+"\x01\x01"), got) {
				t.Fatalf("the server got %q first", got)
			}
			return
		}
		for len(b) > 0 {
			n := map[byte]int{0: 20, 3: 10, 150: 10}[b[0]]
			switch {
			case b[0] == 2:
				n = 4 + 4*int(binary.BigEndian.Uint16(b[2:]))
			case b[0] == 248:
				n = 9 + int(b[8])
			case n == 0:
				t.Fatalf("the server got message %d", b[0])
			}
			b = b[n:]
		}
	})
}
