package guest

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
)

const markStart = "\n[safepit: "

func mark(left int64) string {
	return fmt.Sprintf(markStart+"%d bytes of output left out here]\n", left)
}

// LeftOut finds the line that says how much is missing where it stands.
var LeftOut = regexp.MustCompile(`\n\[safepit: (\d+) bytes of output left out here\]\n`)

// headTail keeps the beginning and the end of what is written to it, max bytes
// in all: what went wrong stands at the end of an output that is too long.
type headTail struct {
	max   int
	head  []byte
	tail  []byte // a ring once it is full
	at    int    // where the ring goes on
	total int64
}

func (b *headTail) Write(p []byte) (int, error) {
	n, half := len(p), b.max/2
	b.total += int64(n)
	if room := half - len(b.head); room > 0 {
		k := min(room, len(p))
		b.head, p = append(b.head, p[:k]...), p[k:]
	}
	size := b.max - half
	if len(p) > size {
		p = p[len(p)-size:]
	}
	if room := size - len(b.tail); room > 0 {
		k := min(room, len(p))
		b.tail, p = append(b.tail, p[:k]...), p[k:]
	}
	for len(p) > 0 {
		k := copy(b.tail[b.at:], p)
		p, b.at = p[k:], (b.at+k)%size
	}
	return n, nil
}

func (b *headTail) truncated() bool { return b.total > int64(b.max) }

// String is all of it or, with a line in the middle that says how much is
// missing there, its two ends. It has at most max bytes then too, and neither
// end is cut inside a character.
func (b *headTail) String() string {
	tail := string(b.tail[b.at:]) + string(b.tail[:b.at])
	if !b.truncated() {
		return string(b.head) + tail
	}
	head := b.head[:len(b.head)-incompleteTail(b.head)]
	drop := 0
	for { // the more is dropped, the longer the line can get
		over := len(head) + len(tail) + len(mark(b.total-int64(len(head)+len(tail)-drop))) - b.max
		if over <= drop {
			break
		}
		drop = over
	}
	for i := 0; i < utf8.UTFMax && drop+i < len(tail); i++ {
		if utf8.RuneStart(tail[drop+i]) {
			drop += i
			break
		}
	}
	tail = tail[min(drop, len(tail)):]
	return string(head) + mark(b.total-int64(len(head)+len(tail))) + tail
}

// keepEnds shortens the output of a command for a client that shows only some
// of its two ends, and asks for that with proto.HeaderKeepOutput.
func keepEnds(r *http.Request, res *proto.ExecResult) {
	var head, tail int
	if n, _ := fmt.Sscanf(r.Header.Get(proto.HeaderKeepOutput), "%d,%d", &head, &tail); n != 2 || head < 0 || tail < 1 || head > maxOutput || tail > maxOutput {
		return
	}
	res.Stdout, res.Stderr = shorten(res.Stdout, head, tail), shorten(res.Stderr, head, tail)
}

// shorten leaves out the middle of s but for about head and at least tail bytes
// at its ends, and says so with the line that headTail puts there. Its number is
// what a client would have counted that got all of s.
func shorten(s string, head, tail int) string {
	from, to := head, len(s)-tail
	if to-from < 1<<10 {
		return s
	}
	// Whole characters: the first byte of one, or of what isn't one.
	for i := 0; i < utf8.UTFMax && from > 0 && !utf8.RuneStart(s[from]); i++ {
		from--
	}
	for i := 0; i < utf8.UTFMax && to > from && !utf8.RuneStart(s[to]); i++ {
		to--
	}
	first, middle, last := s[:from], s[from:to], s[to:]
	if strings.Contains(first, markStart) || strings.Contains(last, markStart) {
		return s // the client would take it for the line put here
	}
	left := int64(len(middle))
	if !utf8.ValidString(middle) {
		for len(middle) > 0 {
			r, n := utf8.DecodeRuneInString(middle)
			if r == utf8.RuneError && n == 1 {
				left += 2 // JSON has a \ufffd in place of the byte
			}
			middle = middle[n:]
		}
	}
	if m := LeftOut.FindStringSubmatchIndex(s); m != nil { // it is missing something already
		n, _ := strconv.ParseInt(s[m[2]:m[3]], 10, 64)
		left += n - int64(m[1]-m[0])
	}
	if left < 0 {
		return s
	}
	return first + mark(left) + last
}
