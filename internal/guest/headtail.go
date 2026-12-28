package guest

import (
	"fmt"
	"unicode/utf8"
)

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
	mark := func(left int64) string { return fmt.Sprintf("\n[safepit: %d bytes of output left out here]\n", left) }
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
