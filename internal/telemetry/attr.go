package telemetry

import (
	"time"
)

// Attr is one attribute of a span, a log record or the resource.
type Attr struct {
	Key string
	v   value
}

type valueKind uint8

const (
	kindString valueKind = iota + 1
	kindInt
	kindFloat
	kindBool
	kindStrings
)

type value struct {
	kind valueKind
	s    string
	n    int64
	f    float64
	ss   []string
}

// String is a text attribute. It is cleaned of what looks like a secret before
// it is sent (scrub.go).
func String(k, v string) Attr { return Attr{k, value{kind: kindString, s: v}} }

// Int is an integer attribute.
func Int(k string, v int) Attr { return Attr{k, value{kind: kindInt, n: int64(v)}} }

// Int64 is an integer attribute.
func Int64(k string, v int64) Attr { return Attr{k, value{kind: kindInt, n: v}} }

// Float is a floating point attribute.
func Float(k string, v float64) Attr { return Attr{k, value{kind: kindFloat, f: v}} }

// Bool is a boolean attribute.
func Bool(k string, v bool) Attr { return Attr{k, value{kind: kindBool, n: b2i(v)}} }

// Strings is a list of texts.
func Strings(k string, v []string) Attr { return Attr{k, value{kind: kindStrings, ss: v}} }

// Millis is a duration, in milliseconds.
func Millis(k string, d time.Duration) Attr { return Float(k, float64(d)/float64(time.Millisecond)) }

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// AsString is the text of a string attribute, "" for the others (tests).
func (a Attr) AsString() string { return a.v.s }

// maxAttrs is how many attributes a span or a log record keeps.
const maxAttrs = 64

// maxValue bounds a text value: the store is shared, and a mistake must stay
// cheap. Tracely cuts at 4 KiB.
const maxValue = 2048

// clean is a, fit to be sent: without what looks like a secret, and not too long.
func (a Attr) clean() Attr {
	if sensitiveKey(a.Key) {
		return String(a.Key, redacted)
	}
	switch a.v.kind {
	case kindString:
		a.v.s = cut(Scrub(a.v.s), maxValue)
	case kindStrings:
		ss := make([]string, 0, min(len(a.v.ss), 32))
		for i, s := range a.v.ss {
			if i == 32 {
				break
			}
			ss = append(ss, cut(Scrub(s), 256))
		}
		a.v.ss = ss
	}
	return a
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Not in the middle of a UTF-8 sequence.
	for n > 0 && s[n]&0xc0 == 0x80 {
		n--
	}
	return s[:n] + "…"
}
