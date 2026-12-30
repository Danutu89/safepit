package oci

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// far is a registry whose layer comes from another host, as from a CDN. The
// answers with the layer go through send.
type far struct {
	*registry
	data  string // of its one file
	blob  []byte
	sent  atomic.Int64
	asked atomic.Int64 // for the layer
}

func newFar(t *testing.T, size int, send func(f *far, w http.ResponseWriter, r *http.Request, from int)) *far {
	t.Helper()
	b := make([]byte, size)
	rand.New(rand.NewSource(1)).Read(b)
	f := &far{data: string(b), blob: layer(t, file("big", string(b)))}
	urls := 0
	var mu sync.Mutex
	used := map[string]bool{}
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the token of the registry went to another host")
		}
		mu.Lock()
		again := used[r.URL.RawQuery]
		used[r.URL.RawQuery] = true
		mu.Unlock()
		if again {
			w.WriteHeader(http.StatusForbidden) // its signature is good for one request
			return
		}
		from := 0
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from)
		f.asked.Add(1)
		send(f, w, r, from)
	}))
	t.Cleanup(cdn.Close)
	away := strings.Replace(cdn.URL, "127.0.0.1", "localhost", 1)
	f.registry = newRegistry(t, nil, f.blob)
	f.registry.login = true
	inner := f.registry.Server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, sum(f.blob)) && r.Header.Get("Authorization") != "" {
			urls++
			http.Redirect(w, r, fmt.Sprintf("%s/?sig=%d", away, urls), http.StatusTemporaryRedirect)
			return
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	f.registry.Server = srv
	return f
}

// part answers with the layer from there on, and breaks off after cut bytes
// when it is not 0.
func (f *far) part(w http.ResponseWriter, from, cut int) {
	b := f.blob[from:]
	if from > 0 {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(f.blob)-1, len(f.blob)))
	}
	f.answer(w, map[bool]int{true: 206, false: 200}[from > 0], b, cut)
}

func (f *far) answer(w http.ResponseWriter, code int, b []byte, cut int) {
	w.Header().Set("Content-Length", fmt.Sprint(len(b)))
	w.WriteHeader(code)
	breaks := cut > 0 && cut < len(b)
	if breaks {
		b = b[:cut]
	}
	n, _ := w.Write(b)
	f.sent.Add(int64(n))
	if breaks {
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
}

// pull checks the layer, and that the room it asked for is all given back.
func (f *far) pull(t *testing.T) error {
	t.Helper()
	var left atomic.Int64
	dir, _, err := f.registry.pull(t, func(p *Puller) {
		p.Limits.Bytes = 1 << 30
		p.Take = func(_ context.Context, size int64) (func(int64), error) {
			left.Add(size)
			return func(n int64) { left.Add(-n) }, nil
		}
	})
	if left.Load() != 0 {
		t.Errorf("%d bytes are still to come after the end", left.Load())
	}
	if err == nil && tree(t, dir) != "big="+f.data {
		t.Error("another layer was unpacked")
	}
	return err
}

// What a connection brought is not asked for again, and a layer whose every
// connection breaks gets there all the same.
func TestDownloadGoesOn(t *testing.T) {
	const size = 8 << 20
	for _, tc := range []struct{ cut, times, asked int }{
		{size * 3 / 4, 1, 2}, {5 << 20, 2, 2}, {2 << 20, 3, 4}, {3 << 20 / 2, 1000, 6},
		{enough / 2, 2, 3}, // two that brought little, and one that is whole
	} {
		t.Run(fmt.Sprintf("cut after %d, %d times", tc.cut, tc.times), func(t *testing.T) {
			t.Parallel()
			f := newFar(t, size, func(f *far, w http.ResponseWriter, _ *http.Request, from int) {
				cut := tc.cut
				if f.asked.Load() > int64(tc.times) {
					cut = 0
				}
				f.part(w, from, cut)
			})
			if err := f.pull(t); err != nil {
				t.Error(err)
			}
			if sent := f.sent.Load(); sent != int64(len(f.blob)) || f.asked.Load() != int64(tc.asked) {
				t.Errorf("%d bytes for a layer of %d in %d requests, want %d", sent, len(f.blob), f.asked.Load(), tc.asked)
			}
		})
	}
	// Tries that bring little, or what an earlier one had, are counted.
	for name, send := range map[string]func(f *far, w http.ResponseWriter, r *http.Request, from int){
		"little":        func(f *far, w http.ResponseWriter, _ *http.Request, from int) { f.part(w, from, 1000) },
		"never further": func(f *far, w http.ResponseWriter, _ *http.Request, _ int) { f.part(w, 0, size/2) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFar(t, size, send)
			if err := f.pull(t); err == nil || !strings.Contains(err.Error(), "could not reach the registry") || f.asked.Load() != tries {
				t.Errorf("%d requests, %v", f.asked.Load(), err)
			}
		})
	}
}

// A registry that gets ranges wrong gives the right layer or an error, in a few
// requests.
func TestDownloadWithoutRanges(t *testing.T) {
	const size, cut = 2 << 20, 3 << 19
	other := make([]byte, size)
	ranged := func(w http.ResponseWriter, s string) { w.Header().Set("Content-Range", s) }
	for name, answer := range map[string]func(f *far, w http.ResponseWriter, from int){
		"all of it": func(f *far, w http.ResponseWriter, _ int) { f.answer(w, 200, f.blob, 0) },
		"from the beginning": func(f *far, w http.ResponseWriter, _ int) {
			ranged(w, fmt.Sprintf("bytes 0-%d/%d", len(f.blob)-1, len(f.blob)))
			f.answer(w, 206, f.blob, 0)
		},
		"no Content-Range": func(f *far, w http.ResponseWriter, from int) { f.answer(w, 206, f.blob[from:], 0) },
		"no sense":         func(f *far, w http.ResponseWriter, from int) { ranged(w, "x"); f.answer(w, 206, f.blob[from:], 0) },
		"of another length": func(f *far, w http.ResponseWriter, from int) {
			ranged(w, fmt.Sprintf("bytes %d-9/10", from))
			f.answer(w, 206, f.blob[from:], 0)
		},
		"another blob": func(f *far, w http.ResponseWriter, from int) {
			ranged(w, fmt.Sprintf("bytes %d-%d/%d", from, len(f.blob)-1, len(f.blob)))
			f.answer(w, 206, other[:len(f.blob)-from], 0)
		},
		"more than there is": func(f *far, w http.ResponseWriter, from int) {
			ranged(w, fmt.Sprintf("bytes %d-%d/*", from, len(f.blob)))
			f.answer(w, 206, append(f.blob[from:len(f.blob):len(f.blob)], 'x'), 0)
		},
		"a range is refused":  func(f *far, w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusRequestedRangeNotSatisfiable) },
		"a range is not here": func(f *far, w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusNotFound) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var cuts atomic.Int64
			cuts.Store(1)
			send := func(f *far, w http.ResponseWriter, _ *http.Request, from int) {
				switch {
				case from > 0:
					answer(f, w, from)
				case cuts.Add(-1) >= 0:
					f.part(w, 0, cut)
				default:
					f.part(w, 0, 0)
				}
			}
			f := newFar(t, size, send)
			if err := f.pull(t); err != nil || f.asked.Load() > 3 {
				t.Errorf("%d requests, %v", f.asked.Load(), err)
			}
			if name == "all of it" {
				return
			}
			// And when what comes without a range breaks every time.
			cuts.Store(1000)
			f = newFar(t, size, send)
			if err := f.pull(t); err == nil || !strings.Contains(err.Error(), "could not reach the registry") || f.asked.Load() > 5 {
				t.Errorf("%d requests, %v", f.asked.Load(), err)
			}
		})
	}
	// Parts that are shorter than what was asked for are parts all the same.
	f := newFar(t, size, func(f *far, w http.ResponseWriter, _ *http.Request, from int) {
		end := min(from+cut/2, len(f.blob))
		ranged(w, fmt.Sprintf("bytes %d-%d/%d", from, end-1, len(f.blob)))
		f.answer(w, map[bool]int{true: 206, false: 200}[from > 0], f.blob[from:end], 0)
	})
	if err := f.pull(t); err != nil || f.sent.Load() != int64(len(f.blob)) {
		t.Errorf("short parts: %d bytes, %v", f.sent.Load(), err)
	}
	// The digest has the last word.
	f = newFar(t, size, func(f *far, w http.ResponseWriter, _ *http.Request, _ int) {
		f.answer(w, 200, make([]byte, len(f.blob)), 0)
	})
	if err := f.pull(t); err == nil || !strings.Contains(err.Error(), "not what its digest says") || f.asked.Load() != 1 {
		t.Errorf("another blob from the beginning: %d requests, %v", f.asked.Load(), err)
	}
}

func stallsAfter(t *testing.T, d time.Duration) {
	old := stallAfter
	stallAfter = d
	t.Cleanup(func() { stallAfter = old })
}

// A registry that stops sending is a connection that broke, whatever it was
// sending.
func TestDownloadThatStops(t *testing.T) {
	stallsAfter(t, 200*time.Millisecond)
	const size = 4 << 20
	stop := func(f *far, w http.ResponseWriter, r *http.Request, from, after int) {
		w.Header().Set("Content-Length", fmt.Sprint(len(f.blob)-from))
		if from > 0 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(f.blob)-1, len(f.blob)))
			w.WriteHeader(http.StatusPartialContent)
		}
		n, _ := w.Write(f.blob[from:][:after])
		f.sent.Add(int64(n))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
	f := newFar(t, size, func(f *far, w http.ResponseWriter, r *http.Request, from int) {
		if f.asked.Load() == 1 {
			stop(f, w, r, from, size/2)
			return
		}
		f.part(w, from, 0)
	})
	if err := f.pull(t); err != nil || f.sent.Load() != int64(len(f.blob)) {
		t.Errorf("one stop: %d bytes for %d, %v", f.sent.Load(), len(f.blob), err)
	}
	f = newFar(t, size, func(f *far, w http.ResponseWriter, r *http.Request, from int) { stop(f, w, r, from, 10) })
	if err := f.pull(t); err == nil || !strings.HasSuffix(err.Error(), "could not reach the registry: it stopped sending") || f.asked.Load() != tries {
		t.Errorf("it stops every time: %d requests, %v", f.asked.Load(), err)
	}
	r := front(t, func(w http.ResponseWriter, r *http.Request) bool {
		w.Write([]byte("{"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		return true
	})
	pullFails(t, r, nil, "it stopped sending")
	// One that is only slow is not stopped.
	f = newFar(t, 4<<10, func(f *far, w http.ResponseWriter, _ *http.Request, from int) {
		w.Header().Set("Content-Length", fmt.Sprint(len(f.blob)))
		for b := f.blob; len(b) > 0; b = b[min(200, len(b)):] {
			w.Write(b[:min(200, len(b))])
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	})
	if err := f.pull(t); err != nil || f.asked.Load() != 1 {
		t.Errorf("a slow one: %d requests, %v", f.asked.Load(), err)
	}
}
