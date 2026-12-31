package runtime

import (
	"bytes"
	"io"
	"sync"
)

// consoleTail is how much of a sandbox's console is kept.
const consoleTail = 32 << 10

// console keeps the end of what a sandbox writes on its console (serial port
// of a VM, stdout/stderr of a container). The guest controls how much it
// writes, so the output must never go unbounded to the node's log or disk.
type console struct {
	mu   sync.Mutex
	buf  []byte
	from io.Closer // what readConsole reads
}

// stop ends readConsole.
func (c *console) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.from != nil {
		c.from.Close()
	}
}

func (c *console) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	if len(p) > consoleTail {
		p = p[len(p)-consoleTail:]
	}
	c.buf = append(c.buf, p...)
	if extra := len(c.buf) - consoleTail; extra > 0 {
		c.buf = append(c.buf[:0], c.buf[extra:]...)
	}
	return n, nil
}

func (c *console) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(bytes.TrimSpace(c.buf))
}
