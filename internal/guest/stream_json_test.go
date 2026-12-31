package guest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
)

// The output of a command is written past encoding/json: the bytes are the same.
func TestStreamWritesWhatJSONWould(t *testing.T) {
	var every strings.Builder
	for r := rune(0); r < 0x3000; r++ {
		every.WriteRune(r)
	}
	for _, text := range []string{
		"plain", "a\"b\\c\n\r\t\b\f\x00\x1f\x7f", "<a href='x'>&amp;</a>", "\u2027\u2028\u2029\u202a", "\ufffd", "é€😀",
		"\xff", "a\xc3", "\xe2\x82", "\xed\xa0\x80", "\xc0\x80", "\xf4\x90\x80\x80", every.String(),
	} {
		want, err := json.Marshal(proto.ExecEvent{Type: "stdout", Data: text})
		if err != nil {
			t.Fatal(err)
		}
		var wire bytes.Buffer
		(&sseWriter{w: &wire}).output("stdout", []byte(text))
		if got := wire.String(); got != fmt.Sprintf("event: stdout\ndata: %s\n\n", want) && utf8.ValidString(text) {
			t.Errorf("%.40q is written as %.200q, want %.200q", text, got, want)
		}
		// Bytes that are no text become U+FFFD, which Go wrote as \ufffd until 1.26.
		if err := ReadSSE(&wire, func(ev proto.ExecEvent) {
			if ev.Type != "stdout" || ev.Data != string([]rune(text)) {
				t.Errorf("%.40q is read as %+v", text, ev)
			}
		}); err != nil {
			t.Error(err)
		}
	}
}

// A character that any two writes cut in half arrives whole, and what never
// becomes one is replaced byte by byte.
func TestStreamCutAnywhere(t *testing.T) {
	const text = "aé€😀\xf0\x9f\x98b\xe2\x82\x80\x80\x80\x80c\xf0\x9f"
	for i := range len(text) + 1 {
		for j := i; j <= len(text); j++ {
			var wire bytes.Buffer
			s := (&sseWriter{w: &wire}).stream("stdout")
			for _, p := range []string{text[:i], text[i:j], text[j:]} {
				if n, err := s.Write([]byte(p)); n != len(p) || err != nil {
					t.Fatal(n, err)
				}
				if len(s.held) >= utf8.UTFMax {
					t.Fatalf("%q is held back", s.held)
				}
			}
			s.flush()
			var got strings.Builder
			if err := ReadSSE(&wire, func(ev proto.ExecEvent) {
				if ev.Data == "" {
					t.Error("an event without text")
				}
				got.WriteString(ev.Data)
			}); err != nil {
				t.Fatal(err)
			}
			if want := string([]rune(text)); got.String() != want {
				t.Fatalf("cut at %d and %d: %q, want %q", i, j, got.String(), want)
			}
		}
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// A write of a command's output costs no memory of its own, and a stream of
// strange output keeps none for later.
func TestStreamAllocations(t *testing.T) {
	sse := &sseWriter{w: discard{}}
	s := sse.stream("stdout")
	p := []byte(strings.Repeat("0123456789 é\n", 32<<10/14))
	s.Write(p)
	if n := testing.AllocsPerRun(100, func() { s.Write(p) }); n > 3 {
		t.Errorf("%v allocations for a write", n)
	}
	s.Write(bytes.Repeat([]byte{1}, 32<<10)) // six times as long in JSON
	if n := cap(sse.buf); n > maxKeptEvent {
		t.Errorf("the stream keeps %d bytes", n)
	}
}
