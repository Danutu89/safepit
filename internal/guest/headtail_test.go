package guest

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestHeadTailKeepsBothEnds(t *testing.T) {
	const max = 1000
	for _, chunk := range []int{1, 7, 499, 500, 501, 5000} {
		for _, n := range []int{0, 1, 499, 500, 501, 999, 1000, 1001, 1500, 12345} {
			var all strings.Builder
			for i := 0; all.Len() < n; i++ {
				fmt.Fprintf(&all, "%d,", i)
			}
			want := all.String()[:n]
			b := headTail{max: max}
			for rest := want; rest != ""; {
				k := min(chunk, len(rest))
				if m, err := b.Write([]byte(rest[:k])); m != k || err != nil {
					t.Fatalf("write: %d %v", m, err)
				}
				rest = rest[k:]
			}
			got := b.String()
			if n <= max {
				if got != want || b.truncated() {
					t.Fatalf("%d bytes in pieces of %d: %d back, truncated %v", n, chunk, len(got), b.truncated())
				}
				continue
			}
			head, rest, _ := strings.Cut(got, "\n[safepit: ")
			mark, tail, ok := strings.Cut(rest, " bytes of output left out here]\n")
			if !ok || !b.truncated() || len(got) > max || len(head) < 400 || len(tail) < 400 ||
				!strings.HasPrefix(want, head) || !strings.HasSuffix(want, tail) || mark != fmt.Sprint(n-len(head)-len(tail)) {
				t.Fatalf("%d bytes in pieces of %d: %d back, %q left out:\n%s", n, chunk, len(got), mark, got)
			}
		}
	}
}

func TestHeadTailDoesNotCutCharacters(t *testing.T) {
	for shift := range 4 {
		b := headTail{max: 1000}
		b.Write([]byte(strings.Repeat("x", shift)))
		for range 2000 {
			b.Write([]byte("🙂"))
		}
		if got := b.String(); !utf8.ValidString(got) || len(got) > 1000 || len(got) < 950 {
			t.Errorf("shifted by %d: %d bytes, valid %v", shift, len(got), utf8.ValidString(got))
		}
	}
	// What was never UTF-8 stays as it is.
	b := headTail{max: 100}
	b.Write([]byte(strings.Repeat("\x80", 500)))
	if got := b.String(); strings.Count(got, "\x80") < 50 {
		t.Errorf("bytes: %q", got)
	}
}
