package transport

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// Many answers of different sandboxes at once, over the same buffers: each caller
// gets the bytes of its own, however short they are.
func TestBuffersLeakNothing(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// In pieces, so that short reads follow long ones in the same buffer.
		for _, n := range []int{bufferSize, 1, bufferSize / 2, 7} {
			io.WriteString(w, strings.Repeat(r.URL.Path[1:], n))
			w.(http.Flusher).Flush()
		}
	}))
	defer backend.Close()
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(&httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) { pr.SetURL(target) }, FlushInterval: -1, BufferPool: &Buffers})
	defer front.Close()
	var wg sync.WaitGroup
	for _, tenant := range "abcdefgh" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				resp, err := http.Get(front.URL + "/" + string(tenant))
				if err != nil {
					t.Error(err)
					return
				}
				got, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if want := bytes.Repeat([]byte(string(tenant)), bufferSize*3/2+8); err != nil || !bytes.Equal(got, want) {
					t.Errorf("%c got %d bytes, %d of them its own, %v", tenant, len(got), bytes.Count(got, []byte(string(tenant))), err)
				}
			}
		}()
	}
	wg.Wait()
}

func TestBuffersKeepOnlyTheirSize(t *testing.T) {
	var b buffers
	b.Put(make([]byte, 10))
	b.Put(nil)
	for range 3 {
		if p := b.Get(); len(p) != bufferSize {
			t.Fatalf("a buffer of %d bytes", len(p))
		}
	}
	b.Put(b.Get())
	if n := testing.AllocsPerRun(100, func() { b.Put(b.Get()) }); n > 1 { // a GC may empty the pool
		t.Errorf("%v allocations to take a buffer and give it back", n)
	}
}
