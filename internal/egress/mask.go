package egress

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"html"
	"io"
	"net/url"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
)

// minMasked is the length of the shortest value that is masked: a shorter one
// would be found in ordinary text.
const minMasked = 8

// masker replaces the values of credentials with as many "*" in what a server
// answers. It is a second line of defence, for servers that repeat what they
// got: one that changes the value first (hex, reversed) gets past it. A nil
// masker changes nothing.
type masker struct{ needles [][]byte }

func newMasker(creds []proto.Credential) *masker {
	m := &masker{}
	for _, c := range creds {
		if c.Shown {
			continue
		}
		token := strings.TrimSpace(c.Value)
		scheme, rest, ok := strings.Cut(token, " ")
		if ok {
			token = strings.TrimSpace(rest)
		}
		m.add(token)
		if ok && strings.EqualFold(scheme, "basic") {
			if b, err := base64.StdEncoding.DecodeString(token); err == nil {
				_, password, _ := strings.Cut(string(b), ":")
				m.add(string(b))
				m.add(password)
			}
		}
	}
	if len(m.needles) == 0 {
		return nil
	}
	return m
}

// add looks for s from now on, as it is and in the encodings it may be
// repeated in.
func (m *masker) add(s string) {
	if len(s) < minMasked {
		return
	}
	forms := []string{s, url.QueryEscape(s), url.PathEscape(s), html.EscapeString(s)}
	for _, escapeHTML := range []bool{true, false} {
		var b strings.Builder
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(escapeHTML)
		if enc.Encode(s) == nil {
			q := strings.TrimSpace(b.String())
			q = q[1 : len(q)-1]
			forms = append(forms, q, strings.ReplaceAll(q, "/", `\/`))
		}
	}
	// In base64 the characters depend on where s begins in a group of three
	// bytes. The ones at the ends, shared with the neighbours, are left out.
	for before := range 3 {
		b := append(make([]byte, before), s...)
		from, to := (before*8+5)/6, len(b)*8/6
		forms = append(forms, base64.RawStdEncoding.EncodeToString(b)[from:to], base64.RawURLEncoding.EncodeToString(b)[from:to])
	}
	for _, f := range forms {
		if !slices.ContainsFunc(m.needles, func(n []byte) bool { return string(n) == f }) {
			m.needles = append(m.needles, []byte(f))
		}
	}
}

// find calls f with the bounds of every occurrence in b, overlapping ones too.
func (m *masker) find(b []byte, f func(start, end int)) {
	for _, n := range m.needles {
		for from := 0; ; {
			i := bytes.Index(b[from:], n)
			if i < 0 {
				break
			}
			f(from+i, from+i+len(n))
			from += i + 1
		}
	}
}

func (m *masker) string(s string) string {
	if m == nil {
		return s
	}
	raw := []byte(s)
	out := bytes.Clone(raw)
	m.find(raw, func(start, end int) { stars(out[start:end]) })
	return string(out)
}

func stars(b []byte) {
	for i := range b {
		b[i] = '*'
	}
}

func (m *masker) writer(w io.Writer) *maskWriter { return &maskWriter{m: m, w: w} }

// maskWriter masks a stream. Only the end of what was written that may be the
// beginning of a value waits for the next bytes, or for Flush.
type maskWriter struct {
	m    *masker
	w    io.Writer
	held []byte
	// carry is how many bytes of held belong to a value that began before it.
	carry int
}

func (w *maskWriter) Write(b []byte) (int, error) {
	if err := w.pass(b, false); err != nil {
		return 0, err
	}
	return len(b), nil
}

// Flush writes what is held; nothing comes after it.
func (w *maskWriter) Flush() error { return w.pass(nil, true) }

func (w *maskWriter) pass(b []byte, last bool) error {
	raw := append(bytes.Clone(w.held), b...)
	cut := len(raw)
	if !last {
		cut -= w.m.beginning(raw)
	}
	out := bytes.Clone(raw)
	stars(out[:w.carry])
	carry := max(w.carry-cut, 0)
	w.m.find(raw, func(start, end int) {
		stars(out[start:end])
		if start < cut {
			carry = max(carry, end-cut)
		}
	})
	w.held, w.carry = raw[cut:], carry
	if cut == 0 {
		return nil
	}
	_, err := w.w.Write(out[:cut])
	return err
}

// beginning is the length of the longest end of b that a value begins with.
func (m *masker) beginning(b []byte) int {
	longest := 0
	for _, n := range m.needles {
		for l := min(len(n)-1, len(b)); l > longest; l-- {
			if bytes.HasSuffix(b, n[:l]) {
				longest = l
			}
		}
	}
	return longest
}
