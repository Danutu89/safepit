package transport

import "sync"

const bufferSize = 32 << 10 // what httputil.ReverseProxy takes by itself

// Buffers is the httputil.BufferPool of every ReverseProxy: without one each
// answer takes 32 KiB of its own. The buffers go from one sandbox to the next, so
// whoever uses one may only ever look at the bytes that it read into it itself.
// ReverseProxy does: it writes buf[:n] of a Read that returned n.
var Buffers buffers

type buffers struct{ pool sync.Pool }

func (b *buffers) Get() []byte {
	if p, ok := b.pool.Get().(*[bufferSize]byte); ok {
		return p[:]
	}
	return make([]byte, bufferSize)
}

// Put takes back a buffer from Get.
func (b *buffers) Put(p []byte) {
	if len(p) == bufferSize {
		b.pool.Put((*[bufferSize]byte)(p))
	}
}
