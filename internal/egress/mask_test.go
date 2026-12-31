package egress

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func masked(m *masker, chunks ...string) string {
	var out bytes.Buffer
	w := m.writer(&out)
	for _, c := range chunks {
		w.Write([]byte(c))
	}
	w.Flush()
	return out.String()
}

func TestMaskWriter(t *testing.T) {
	m := newMasker([]proto.Credential{{Value: "Bearer abcabcabd"}, {Value: "abcabcabdefgh"}, {Value: "short"}})
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"nothing here", "nothing here"},
		{"abcabcabd", "*********"},
		{"xabcabcabdx", "x*********x"},
		{"abcabcabcabd", "abc*********"},
		{"abcabcabdefgh", "*************"},
		{"abcabcabdefgX", "*********efgX"},
		{"abcabcabdabcabcabd", "******************"},
		{"abcabcab", "abcabcab"},
		{"a short value stays", "a short value stays"},
	} {
		if got := m.string(tc.in); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.in, got, tc.want)
		}
		for size := 1; size <= len(tc.in); size++ {
			var chunks []string
			for s := tc.in; s != ""; {
				n := min(size, len(s))
				chunks, s = append(chunks, s[:n]), s[n:]
			}
			if got := masked(m, chunks...); got != tc.want {
				t.Errorf("%q in pieces of %d: %q, want %q", tc.in, size, got, tc.want)
			}
		}
	}
}

// Only the bytes that may begin a value wait for the next ones.
func TestMaskWriterHoldsOnlyABeginning(t *testing.T) {
	m := newMasker([]proto.Credential{{Value: "abcabcabd"}})
	var out bytes.Buffer
	w := m.writer(&out)
	for _, step := range []struct{ in, out string }{
		{"text", "text"}, {" abca", "text "}, {"!", "text abca!"}, {"abcabcab", "text abca!"}, {"d.", "text abca!*********."},
	} {
		if n, err := w.Write([]byte(step.in)); n != len(step.in) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
		if out.String() != step.out {
			t.Fatalf("after %q: %q, want %q", step.in, out.String(), step.out)
		}
	}
}

func FuzzMaskWriter(f *testing.F) {
	f.Add("say abcabcabd and abcabcabdefgh", uint8(3))
	f.Add("abcabcabcabdefgabcabcabd", uint8(1))
	m := newMasker([]proto.Credential{{Value: "abcabcabd"}, {Value: "abcabcabdefgh"}, {Value: "cabdefgabc"}})
	f.Fuzz(func(t *testing.T, s string, size uint8) {
		var chunks []string
		for r := s; r != ""; {
			n := min(int(size)+1, len(r))
			chunks, r = append(chunks, r[:n]), r[n:]
		}
		got := masked(m, chunks...)
		if got != m.string(s) {
			t.Fatalf("%q in pieces: %q, whole: %q", s, got, m.string(s))
		}
		if len(got) != len(s) || strings.Contains(got, "abcabcabd") || strings.Contains(got, "cabdefgabc") {
			t.Fatalf("%q became %q", s, got)
		}
	})
}

// The id of an account is in a header like a secret, but the client in the
// sandbox knows it and looks for it in the answers.
func TestMaskerLeavesWhatIsShown(t *testing.T) {
	const id = "0b7e4c1a-1111-2222-3333-444455556666"
	m := newMasker([]proto.Credential{{Header: "Authorization", Value: "Bearer the-real-token"}, {Header: "ChatGPT-Account-ID", Value: id, Shown: true}})
	if got, want := m.string(`{"id":"`+id+`","token":"the-real-token"}`), `{"id":"`+id+`","token":"**************"}`; got != want {
		t.Errorf("%s, want %s", got, want)
	}
}
