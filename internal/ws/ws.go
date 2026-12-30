// Package ws is the part of WebSocket (RFC 6455) a terminal session needs:
// whole messages both ways, pings and a clean close. No extensions.
package ws

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA

	// Close codes.
	CloseNormal   = 1000
	CloseProtocol = 1002
	ClosePolicy   = 1008
	CloseTooBig   = 1009
	CloseInternal = 1011

	guid = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	// closeWait is how long Close waits for the last write to go out.
	closeWait = 2 * time.Second
	// pongWait is how long a pong keeps Read from the next message.
	pongWait = 100 * time.Millisecond
)

// CloseError is what Read returns after the other side closed properly.
type CloseError struct {
	Code   int
	Reason string
}

func (e *CloseError) Error() string {
	return fmt.Sprintf("websocket closed: %d %s", e.Code, e.Reason)
}

// Conn is one WebSocket. One goroutine may read while others write.
type Conn struct {
	r      *bufio.Reader
	c      io.ReadWriteCloser
	client bool // masks what it sends; the server refuses what is not masked
	max    int

	wmu    sync.Mutex
	closed bool                   // a close frame was sent
	ping   atomic.Pointer[[]byte] // the last one, until its pong has its turn
	once   sync.Once

	// OnPong, if it is set before the first Read, gets what a pong carries.
	OnPong func(p []byte)

	seen chan struct{} // has a value after something arrived
	done chan struct{}
}

func newConn(r *bufio.Reader, c io.ReadWriteCloser, client bool, max int) *Conn {
	return &Conn{r: r, c: c, client: client, max: max, seen: make(chan struct{}, 1), done: make(chan struct{})}
}

func accept(key string) string {
	h := sha1.Sum([]byte(key + guid))
	return base64.StdEncoding.EncodeToString(h[:])
}

func hasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// Requested reports whether r asks for a WebSocket.
func Requested(r *http.Request) bool {
	return hasToken(r.Header, "Connection", "upgrade") && hasToken(r.Header, "Upgrade", "websocket")
}

// Accept takes over the connection of r, for messages of at most max bytes.
// After an error it has already answered.
func Accept(w http.ResponseWriter, r *http.Request, max int) (*Conn, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	raw, err := base64.StdEncoding.DecodeString(key)
	switch {
	case r.ProtoMajor != 1:
		http.Error(w, "a websocket needs HTTP/1.1", http.StatusHTTPVersionNotSupported)
		return nil, errors.New("websocket: not HTTP/1.1")
	case !Requested(r):
		w.Header().Set("Upgrade", "websocket")
		http.Error(w, "this endpoint is a websocket", http.StatusUpgradeRequired)
		return nil, errors.New("websocket: not an upgrade")
	case r.Header.Get("Sec-WebSocket-Version") != "13":
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "websocket version 13 is required", http.StatusUpgradeRequired)
		return nil, errors.New("websocket: bad version")
	case err != nil || len(raw) != 16:
		http.Error(w, "bad Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("websocket: bad key")
	}
	c, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "the connection cannot be upgraded", http.StatusInternalServerError)
		return nil, err
	}
	_ = c.SetDeadline(time.Time{})
	if _, err := io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept(key)+"\r\n\r\n"); err != nil {
		c.Close()
		return nil, err
	}
	return newConn(rw.Reader, c, false, max), nil
}

// StatusError is an answer other than 101.
type StatusError struct {
	Response *http.Response // with its body, which the caller closes
}

func (e *StatusError) Error() string { return "websocket: " + e.Response.Status }

// Dial opens a WebSocket to an http or https URL, over a transport that speaks
// HTTP/1.1. ctx ends the connection too.
func Dial(ctx context.Context, rt http.RoundTripper, u string, h http.Header, max int) (*Conn, error) {
	to, err := url.Parse(u)
	if err != nil {
		return nil, err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])
	req := (&http.Request{Method: http.MethodGet, URL: to, Host: to.Host, Header: h.Clone()}).WithContext(ctx)
	if req.Header == nil {
		req.Header = http.Header{}
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", key)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, &StatusError{resp}
	}
	c, ok := resp.Body.(io.ReadWriteCloser)
	if !ok || resp.Header.Get("Sec-WebSocket-Accept") != accept(key) {
		resp.Body.Close()
		return nil, errors.New("websocket: the server did not accept it")
	}
	return newConn(bufio.NewReader(c), c, true, max), nil
}

// KeepAlive pings every interval, and drops the connection when nothing at all
// arrived for two of them: a peer that vanished sends no goodbye. Until the
// connection is closed.
func (c *Conn) KeepAlive(interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	missed := 0
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
		}
		select {
		case <-c.seen:
			missed = 0
		default:
			missed++
		}
		if missed > 2 {
			c.drop()
			return
		}
		// Not in this goroutine: a peer that does not read would block it here.
		go func() { _ = c.write(opPing, nil) }()
	}
}

func (c *Conn) drop() {
	c.once.Do(func() {
		close(c.done)
		c.c.Close()
	})
}

// pong answers a ping, or only the last of those that came while another write
// goes on. That one is not waited for: the other side may take what is written
// only once what it sent is read.
func (c *Conn) pong(p []byte) error {
	if c.ping.Swap(&p) != nil {
		return nil // one waits already
	}
	done := make(chan error, 1)
	go func() {
		c.wmu.Lock()
		defer c.wmu.Unlock()
		done <- c.writeLocked(opPong, *c.ping.Swap(nil))
	}()
	t := time.NewTimer(pongWait)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-t.C:
		return nil
	}
}

func (c *Conn) write(op byte, p []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.writeLocked(op, p)
}

func (c *Conn) writeLocked(op byte, p []byte) error {
	if c.closed {
		return errors.New("websocket: closed")
	}
	c.closed = op == opClose
	b := make([]byte, 0, len(p)+14)
	b = append(b, 0x80|op)
	mask := byte(0)
	if c.client {
		mask = 0x80
	}
	switch {
	case len(p) < 126:
		b = append(b, mask|byte(len(p)))
	case len(p) <= 0xFFFF:
		b = binary.BigEndian.AppendUint16(append(b, mask|126), uint16(len(p)))
	default:
		b = binary.BigEndian.AppendUint64(append(b, mask|127), uint64(len(p)))
	}
	if !c.client {
		b = append(b, p...)
	} else {
		var k [4]byte
		if _, err := rand.Read(k[:]); err != nil {
			return err
		}
		b = append(b, k[:]...)
		for i, x := range p {
			b = append(b, x^k[i&3])
		}
	}
	_, err := c.c.Write(b)
	return err
}

// Write sends p as one binary message.
func (c *Conn) Write(p []byte) error { return c.write(opBinary, p) }

// Ping sends p, of at most 125 bytes, which the other side returns in a pong
// once it has read all that was sent before.
func (c *Conn) Ping(p []byte) error { return c.write(opPing, p) }

// WriteText sends p as one text message.
func (c *Conn) WriteText(p []byte) error { return c.write(opText, p) }

// Read returns the next message and whether it is text. A *CloseError means
// that the other side is done.
func (c *Conn) Read() (msg []byte, text bool, err error) {
	started := false
	for {
		fin, op, p, err := c.frame(c.max - len(msg))
		if err != nil {
			return nil, false, err
		}
		switch op {
		case opPing:
			if err := c.pong(p); err != nil {
				return nil, false, err
			}
			continue
		case opPong:
			if c.OnPong != nil {
				c.OnPong(p)
			}
			continue
		case opClose:
			e := &CloseError{Code: 1005}
			if len(p) >= 2 {
				e.Code, e.Reason = int(binary.BigEndian.Uint16(p)), string(p[2:])
			}
			_ = c.write(opClose, p)
			return nil, false, e
		case opText, opBinary:
			if started {
				return nil, false, c.fail(CloseProtocol, "a message inside another")
			}
			started, text = true, op == opText
		case opContinuation:
			if !started {
				return nil, false, c.fail(CloseProtocol, "nothing to continue")
			}
		default:
			return nil, false, c.fail(CloseProtocol, "unknown opcode")
		}
		msg = append(msg, p...)
		if fin {
			if text && !utf8.Valid(msg) {
				return nil, false, c.fail(1007, "text that is not UTF-8")
			}
			return msg, text, nil
		}
	}
}

func (c *Conn) frame(left int) (fin bool, op byte, p []byte, err error) {
	var h [8]byte
	if _, err = io.ReadFull(c.r, h[:2]); err != nil {
		return
	}
	select {
	case c.seen <- struct{}{}:
	default:
	}
	fin, op = h[0]&0x80 != 0, h[0]&0x0F
	masked, n := h[1]&0x80 != 0, uint64(h[1]&0x7F)
	control := op >= opClose
	if h[0]&0x70 != 0 || masked == c.client || control && (!fin || n > 125) {
		err = c.fail(CloseProtocol, "bad frame")
		return
	}
	switch n {
	case 126:
		if _, err = io.ReadFull(c.r, h[:2]); err != nil {
			return
		}
		n = uint64(binary.BigEndian.Uint16(h[:]))
	case 127:
		if _, err = io.ReadFull(c.r, h[:]); err != nil {
			return
		}
		n = binary.BigEndian.Uint64(h[:])
	}
	if !control && n > uint64(max(left, 0)) {
		err = c.fail(CloseTooBig, "message too big")
		return
	}
	var k [4]byte
	if masked {
		if _, err = io.ReadFull(c.r, k[:]); err != nil {
			return
		}
	}
	p = make([]byte, n)
	if _, err = io.ReadFull(c.r, p); err != nil {
		return
	}
	if masked {
		for i := range p {
			p[i] ^= k[i&3]
		}
	}
	return
}

func (c *Conn) fail(code int, reason string) error {
	c.Close(code, reason)
	return errors.New("websocket: " + reason)
}

// Close says goodbye and closes the connection. A peer that does not read
// holds it up for a moment, no more.
func (c *Conn) Close(code int, reason string) {
	t := time.AfterFunc(closeWait, c.drop)
	defer t.Stop()
	p := binary.BigEndian.AppendUint16(nil, uint16(code))
	_ = c.write(opClose, append(p, reason[:min(len(reason), 123)]...))
	c.drop()
}
