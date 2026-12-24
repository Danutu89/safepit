package ptywire

import (
	"bytes"
	"io"
	"testing"
)

func TestFrames(t *testing.T) {
	var b bytes.Buffer
	in := []Frame{{Stdin, []byte("a")}, {Stdout, []byte{}}, ResizeFrame(300, 65535), ExitFrame(-1), {Stdout, bytes.Repeat([]byte("x"), MaxData)}}
	for _, f := range in {
		if err := Write(&b, f); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range in {
		f, err := Read(&b)
		if err != nil || f.Type != want.Type || !bytes.Equal(f.Data, want.Data) {
			t.Fatalf("got %+v, %v; want %+v", f, err, want)
		}
	}
	if _, err := Read(&b); err != io.EOF {
		t.Errorf("at the end: %v", err)
	}
	if r, c, err := in[2].Size(); r != 300 || c != 65535 || err != nil {
		t.Errorf("size = %d %d %v", r, c, err)
	}
	if n, err := in[3].Code(); n != -1 || err != nil {
		t.Errorf("code = %d %v", n, err)
	}
	if err := Write(&b, Frame{Stdin, make([]byte, MaxData+1)}); err == nil {
		t.Error("wrote a frame that is too big")
	}
	for name, raw := range map[string][]byte{
		"too big":   {Stdin, 0, 1, 0, 1},
		"cut short": {Stdin, 0, 0, 0, 2, 'a'},
		"no header": {Stdin, 0},
	} {
		if _, err := Read(bytes.NewReader(raw)); err == nil || err == io.EOF {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := Parse(raw); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	if _, err := Parse([]byte{Stdin, 0, 0, 0, 1, 'a', 'b'}); err == nil {
		t.Error("parsed a frame with something after it")
	}
}
