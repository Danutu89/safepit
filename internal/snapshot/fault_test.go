package snapshot

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// faultyS3 is the way to the bucket, on which the requests from number first
// to number last go wrong.
type faultyS3 struct {
	next        http.RoundTripper
	n           atomic.Int64
	first, last int64
	do          func(r *http.Request, next http.RoundTripper) (*http.Response, error)
}

func (f *faultyS3) RoundTrip(r *http.Request) (*http.Response, error) {
	if n := f.n.Add(1); n < f.first || n > f.last {
		return f.next.RoundTrip(r)
	}
	return f.do(r, f.next)
}

// hit reports whether a request went wrong.
func (f *faultyS3) hit() bool { return f.n.Load() >= f.first }

// refused is a request that the bucket turns down, as after a change of its
// policy.
func refused(r *http.Request, _ http.RoundTripper) (*http.Response, error) {
	return answer(r, http.StatusForbidden, "<Error><Code>AccessDenied</Code><Message>no</Message></Error>"), nil
}

// unreachable is a bucket whose network is gone.
func unreachable(*http.Request, http.RoundTripper) (*http.Response, error) {
	return nil, errors.New("connection reset by peer")
}

// cut is an answer whose connection ends in the middle of the body.
func cut(r *http.Request, next http.RoundTripper) (*http.Response, error) {
	resp, err := next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(b[:len(b)/2]), errReader{}))
	return resp, nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

var faultKinds = map[string]struct {
	do   func(*http.Request, http.RoundTripper) (*http.Response, error)
	last int64 // how many requests after the first go wrong too
}{
	"refused":     {refused, 0},
	"unreachable": {unreachable, 1 << 40},
	"cut":         {cut, 1 << 40},
}

// eachFault calls run with a store whose request number 1, then 2, … goes wrong,
// in every way, until run needs fewer requests. run makes the bucket and the
// store, hands the store to faulty and checks what is left.
func eachFault(t *testing.T, least int, run func(t *testing.T, step int, faulty func(*S3) *faultyS3) (hit bool)) {
	for name, kind := range faultKinds {
		t.Run(name, func(t *testing.T) {
			for step := 1; ; step++ {
				if step > 300 {
					t.Fatal("it never ends")
				}
				hit := run(t, step, func(s *S3) *faultyS3 {
					f := &faultyS3{next: s.client.Transport, first: int64(step), last: int64(step) + kind.last, do: kind.do}
					s.client.Transport = f
					s.retryWait = time.Microsecond
					return f
				})
				if t.Failed() {
					t.Fatalf("at request %d", step)
				}
				if !hit {
					if step <= least {
						t.Fatalf("it took only %d requests, want more than %d", step-1, least)
					}
					return
				}
			}
		})
	}
}

func (f *fakeS3) openUploads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.uploads)
}

func putBytes(s *S3, key string, b []byte) error {
	_, err := s.Put(context.Background(), key, bytes.NewReader(b))
	return err
}

// An upload in parts that fails at any request is an error, the object stays
// what it was, and its parts, which cost money and no list shows, go away as
// long as the bucket can be reached.
func TestMultipartUploadFails(t *testing.T) {
	old, big := []byte("old"), bytes.Repeat([]byte("0123456789"), 5)
	eachFault(t, 3, func(t *testing.T, step int, faulty func(*S3) *faultyS3) bool {
		f := newFakeS3(t)
		s := NewS3(testS3Config(f, t.TempDir()))
		if err := putBytes(s, "k", old); err != nil {
			t.Fatal(err)
		}
		if int64(len(big)) <= s.Config.PartSize {
			t.Fatalf("%d bytes go in one part of %d", len(big), s.Config.PartSize)
		}
		net := faulty(s)
		err := putBytes(s, "k", big)
		want := big
		if err != nil {
			want = old
		}
		if err == nil && f.openUploads() != 0 {
			t.Errorf("the upload is said to be done and is still open")
		}
		if net.first == net.last && net.hit() {
			if err == nil {
				t.Error("a refused request, and the upload is said to be done")
			}
			if n := f.openUploads(); n != 0 {
				t.Errorf("%d uploads left open", n)
			}
		}
		got, gerr := readAllGet(t, NewS3(testS3Config(f, t.TempDir())), "k")
		// An answer that was lost after the bucket did what it was asked for
		// is the only case in which the new object may be there.
		if gerr != nil || !bytes.Equal(got, want) && (err == nil || !bytes.Equal(got, big)) {
			t.Errorf("the object is %q (%v) after %v", got, gerr, err)
		}
		return net.hit()
	})
}

// The body of an upload may fail too: the reader of a snapshot's part.
func TestPutFromABrokenReader(t *testing.T) {
	broken := errors.New("disk I/O error")
	f := newFakeS3(t)
	s := NewS3(testS3Config(f, t.TempDir()))
	size := int(s.Config.PartSize)
	for _, n := range []int{0, 1, size - 1, size, size + 1, 2 * size, 2*size + 1} {
		_, err := s.Put(t.Context(), "k", io.MultiReader(bytes.NewReader(make([]byte, n)), &brokenReader{broken}))
		if !errors.Is(err, broken) {
			t.Errorf("%d bytes, then an error: %v", n, err)
		}
		if k := f.keys(""); len(k) != 0 {
			t.Errorf("%d bytes, then an error: stored %v", n, k)
		}
		if u := f.openUploads(); u != 0 {
			t.Errorf("%d bytes, then an error: %d uploads left open", n, u)
		}
	}
}

// S3 takes at most 10000 parts: a bigger body is refused, and what went up
// of it is dropped.
func TestTooManyParts(t *testing.T) {
	f := newFakeS3(t)
	s := NewS3(testS3Config(f, t.TempDir()))
	s.Config.PartSize = 1
	if err := putBytes(s, "k", make([]byte, 10001)); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Errorf("err = %v", err)
	}
	if n := f.openUploads(); n != 0 || len(f.keys("")) != 0 {
		t.Errorf("%d uploads left open, stored %v", n, f.keys(""))
	}
}

type brokenReader struct{ err error }

func (r *brokenReader) Read([]byte) (int, error) { return 0, r.err }

// The bucket has to say which upload it began and what it got.
func TestMultipartAnswersWithoutTheirPoint(t *testing.T) {
	for name, change := range map[string]func(r *http.Request, resp *http.Response) *http.Response{
		"no upload id": func(r *http.Request, resp *http.Response) *http.Response {
			if r.Method == http.MethodPost && r.URL.Query().Has("uploads") {
				return answer(r, http.StatusOK, "<InitiateMultipartUploadResult></InitiateMultipartUploadResult>")
			}
			return resp
		},
		"no ETag": func(r *http.Request, resp *http.Response) *http.Response {
			if r.Method == http.MethodPut {
				resp.Header.Del("ETag")
			}
			return resp
		},
	} {
		f := newFakeS3(t)
		s := NewS3(testS3Config(f, t.TempDir()))
		next := s.client.Transport
		s.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			resp, err := next.RoundTrip(r)
			if err != nil {
				return nil, err
			}
			return change(r, resp), nil
		})
		if err := putBytes(s, "k", make([]byte, 50)); err == nil {
			t.Errorf("%s: the upload is said to be done", name)
		}
		if len(f.keys("")) != 0 {
			t.Errorf("%s: something was stored", name)
		}
	}
}

// Only a 404 says that an object is not there. A bucket that refuses, or that
// can't be reached, is not an empty one: whoever asks would start over a
// sandbox that has a snapshot.
func TestFailedRequestsAreNotMissingObjects(t *testing.T) {
	f := newFakeS3(t)
	f.listPageSize = 1
	seed := NewS3(testS3Config(f, t.TempDir()))
	for _, k := range []string{"p/a", "p/b", "p/c"} {
		if err := putBytes(seed, k, []byte(k)); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	for name, op := range map[string]func(s *S3) error{
		"get":  func(s *S3) error { _, err := readAllGet(t, s, "p/a"); return err },
		"stat": func(s *S3) error { _, err := s.Stat(ctx, "p/a"); return err },
		"list": func(s *S3) error {
			l, err := s.List(ctx, "p/")
			if err == nil && len(l) != 3 {
				t.Errorf("a list of %d objects of 3", len(l))
			}
			return err
		},
		"local copy":  func(s *S3) error { _, err := s.LocalPath("p/a"); return err },
		"delete":      func(s *S3) error { return s.Delete(ctx, "p/nothing") },
		"stored size": func(s *S3) error { _, err := StoredSize(ctx, s, "p/"); return err },
		"manifest":    func(s *S3) error { _, err := GetManifest(ctx, s, "p/"); return err },
		"block list":  func(s *S3) error { _, err := OpenPart(ctx, s, "sandboxes/a/x.blocks"); return err },
		"paged":       func(s *S3) error { _, err := s.OpenPaged(ctx, "sandboxes/a/x.blocks"); return err },
	} {
		t.Run(name, func(t *testing.T) {
			for _, do := range []func(*http.Request, http.RoundTripper) (*http.Response, error){refused, unreachable} {
				for first := int64(1); ; first++ {
					s := NewS3(testS3Config(f, t.TempDir()))
					s.retryWait = time.Microsecond
					net := &faultyS3{next: s.client.Transport, first: first, last: 1 << 40, do: do}
					s.client.Transport = net
					err := op(s)
					if !net.hit() {
						break
					}
					if err == nil || errors.Is(err, ErrNotFound) {
						t.Fatalf("request %d failed, the caller got %v", first, err)
					}
				}
			}
		})
	}
	if n := len(f.keys("p/")); n != 3 {
		t.Errorf("%d objects of 3 left", n)
	}
}

// A snapshot that fails at any request is an error or a snapshot that
// restores, and the one before it, of the same sandbox, still restores until
// it is replaced. Trying again works.
func TestSnapshotFails(t *testing.T) {
	const key = "sandboxes/a/hibernate/rootfs"
	for name, newStore := range map[string]func(*testing.T, *fakeS3) *S3{"blocks": newBlockS3, "packs": newPackS3} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			image := sparseFile(t, dir, "template.ext4", 1<<20, map[int64]int64{0: 10, 1: 11, 2: 12})
			first := filepath.Join(dir, "first.ext4")
			cloneFile(t, image, first)
			writeBlock(t, first, 2, 50)
			second := filepath.Join(dir, "second.ext4")
			cloneFile(t, first, second)
			writeBlock(t, second, 5, 51)
			eachFault(t, 6, func(t *testing.T, step int, faulty func(*S3) *faultyS3) bool {
				f := newFakeS3(t)
				putFile(t, newStore(t, f), newManifest(), "sandboxes/a/hibernate/", "rootfs", first, BlockOptions{Base: image})
				// Another node, that knows nothing of the bucket yet.
				s := newStore(t, f)
				net := faulty(s)
				snap := func() error {
					fh, err := os.Open(second)
					if err != nil {
						t.Fatal(err)
					}
					defer fh.Close()
					m := newManifest()
					if _, err := PutFile(t.Context(), s, m, "sandboxes/a/hibernate/", "rootfs", fh, BlockOptions{Base: image}); err != nil {
						if len(m.Parts)+len(m.Blocks) != 0 {
							t.Errorf("the manifest names a part that failed: %+v", m)
						}
						return err
					}
					return nil
				}
				err := snap()
				hit := net.hit()
				restore := func(want ...string) {
					t.Helper()
					p, err := newStore(t, f).LocalPath(key + BlocksSuffix)
					if err != nil {
						t.Errorf("no snapshot restores: %v", err)
						return
					}
					got, err := os.ReadFile(p)
					if err != nil {
						t.Fatal(err)
					}
					for _, w := range want {
						b, err := os.ReadFile(w)
						if err != nil {
							t.Fatal(err)
						}
						if bytes.Equal(got, b) {
							return
						}
					}
					t.Error("what restores is no snapshot that was taken")
				}
				if err == nil {
					restore(second)
				} else {
					restore(first, second)
				}
				net.first = 1 << 50
				if err := snap(); err != nil {
					t.Errorf("trying again: %v", err)
				}
				restore(second)
				return hit
			})
		})
	}
}

// A clean-up that fails at any request deletes nothing that a snapshot needs,
// and the next one finishes the work.
func TestSweepFails(t *testing.T) {
	const prefix = "sandboxes/a/hibernate/"
	disk := sparseFile(t, t.TempDir(), "rootfs", 1<<20, map[int64]int64{0: 1, 1: 2, 2: 3})
	ctx := t.Context()
	eachFault(t, 3, func(t *testing.T, step int, faulty func(*S3) *faultyS3) bool {
		f := newFakeS3(t)
		s := newBlockS3(t, f)
		putFile(t, s, newManifest(), prefix, "rootfs", disk, BlockOptions{})
		putFile(t, s, newManifest(), prefix, "gone", sparseFile(t, t.TempDir(), "gone", 1<<20, map[int64]int64{0: 8, 1: 9}), BlockOptions{})
		if err := s.Delete(ctx, prefix+"gone"+BlocksSuffix); err != nil {
			t.Fatal(err)
		}
		before := len(f.keys(""))
		net := faulty(s)
		err := s.Sweep(ctx, prefix)
		if left := len(f.keys("")); err == nil && left != before-2 {
			t.Errorf("the sweep is said to be done, and left %d objects of %d, want two less", left, before)
		}
		if p, err := newBlockS3(t, f).LocalPath(prefix + "rootfs" + BlocksSuffix); err != nil {
			t.Errorf("the snapshot is lost: %v", err)
		} else {
			sameBytes(t, p, disk)
		}
		if err := newBlockS3(t, f).Sweep(ctx, prefix); err != nil {
			t.Fatal(err)
		}
		if after := len(f.keys("")); after != before-2 {
			t.Errorf("%d objects of %d after a sweep that worked, want two less", after, before)
		}
		return net.hit()
	})
}

// The same for the images: a prune that fails leaves them usable, or says to
// the nodes that they are going.
func TestPruneBasesFails(t *testing.T) {
	const week = 7 * 24 * time.Hour
	opt := PruneOptions{OlderThan: 48 * time.Hour, Delete: true}
	eachFault(t, 6, func(t *testing.T, step int, faulty func(*S3) *faultyS3) bool {
		x := newImageFixture(t)
		deletePrefix(t, x.s, "sandboxes/")
		x.f.age("", week)
		ageMarks(x.s, week)
		pruner := newBlockS3(t, x.f)
		net := faulty(pruner)
		_, err := pruner.PruneBases(t.Context(), opt)
		hit := net.hit()
		// Only the mark that a prune leaves in the end may stay without an error.
		if err == nil && len(x.f.keys("bases/")) > 1 {
			t.Errorf("the prune is said to be done and left %v", x.f.keys("bases/"))
		}
		// A node goes on, with the image or without.
		x.snapshot(t, x.s, "late")
		x.restores(t, "late")
		// Once the mark is old, a prune cleans up after the failed one.
		x.f.age("bases/", week)
		x.f.age("bases/", week)
		if _, err := newBlockS3(t, x.f).PruneBases(t.Context(), opt); err != nil {
			t.Errorf("the next prune: %v", err)
		}
		x.restores(t, "late")
		for _, k := range x.f.keys("bases/") {
			if strings.Contains(k, "/retired/") {
				t.Errorf("a mark stays: %s", k)
			}
		}
		return hit
	})
}

// Deleting what is under a prefix, listing or reading: a stopped caller gets
// its own error, not the store's.
func TestStoppedRequests(t *testing.T) {
	f := newFakeS3(t)
	s := newBlockS3(t, f)
	disk := sparseFile(t, t.TempDir(), "rootfs", 1<<20, map[int64]int64{0: 1, 1: 2})
	putFile(t, s, newManifest(), "sandboxes/a/hibernate/", "rootfs", disk, BlockOptions{})
	before := len(f.keys(""))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	fh, err := os.Open(disk)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	const list = "sandboxes/a/hibernate/rootfs.blocks"
	for name, op := range map[string]func() error{
		"put blocks": func() error {
			_, err := s.PutBlocks(ctx, "sandboxes/b/hibernate/rootfs.blocks", fh, BlockOptions{Base: disk})
			return err
		},
		"put":   func() error { _, err := s.Put(ctx, "k", strings.NewReader("x")); return err },
		"get":   func() error { _, err := s.Get(ctx, list); return err },
		"list":  func() error { _, err := s.List(ctx, ""); return err },
		"sweep": func() error { return s.Sweep(ctx, "sandboxes/a/") },
		"prune": func() error {
			_, err := s.PruneBases(ctx, PruneOptions{OlderThan: 48 * time.Hour, Delete: true})
			return err
		},
	} {
		if err := op(); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if after := len(f.keys("")); after != before {
		t.Errorf("%d objects of %d", after, before)
	}
}

// A template image that changes while it is read is not stored under the name
// of the old one: every sandbox would get its bytes.
func TestImageThatChangesIsNotStored(t *testing.T) {
	x := &imageFixture{f: newFakeS3(t)}
	x.s = newBlockS3(t, x.f)
	dir := t.TempDir()
	x.image = sparseFile(t, dir, "template.ext4", 1<<20, map[int64]int64{0: 10, 1: 11, 2: 12})
	x.own = filepath.Join(dir, "rootfs.ext4")
	cloneFile(t, x.image, x.own)
	// The first request comes after the image was read.
	ran := x.f.atStep(0, func() { writeBlock(t, x.image, 1, 99) })
	st := x.snapshot(t, x.s, "a")
	if !ran.Load() {
		t.Fatal("the image did not change")
	}
	if st.BaseBlocks != 0 {
		t.Errorf("%d blocks of the snapshot are said to be in an image that isn't stored", st.BaseBlocks)
	}
	for _, k := range x.f.keys("bases/") {
		if strings.HasSuffix(k, BlocksSuffix) {
			t.Errorf("the image is stored: %s", k)
		}
	}
	x.restores(t, "a")

	// One that is a directory, or missing, costs only the saving.
	for name, base := range map[string]string{"dir": dir, "missing": filepath.Join(dir, "none")} {
		st := putFile(t, x.s, newManifest(), "sandboxes/"+name+"/hibernate/", "rootfs", x.own, BlockOptions{Base: base})
		if st.BaseBlocks != 0 {
			t.Errorf("%s: %+v", name, st)
		}
		x.restores(t, name)
	}
}

// A list under the name of an image that says something else about it stops
// the snapshot: its blocks would come from there.
func TestStoredImageThatIsAnother(t *testing.T) {
	x := newImageFixture(t)
	key := "snap/" + baseIndexKey(x.id)
	x.f.mu.Lock()
	good := x.f.objects[key]
	x.f.mu.Unlock()
	idx, err := parseBlockIndex(good.data)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*blockIndex){
		"other size":   func(i *blockIndex) { i.Size += i.BlockSize },
		"fewer blocks": func(i *blockIndex) { i.Blocks = i.Blocks[:1] },
		"other bytes": func(i *blockIndex) {
			i.Blocks = append([]blockEntry{}, i.Blocks...)
			i.Blocks[0].Hash = i.Blocks[1].Hash
		},
	} {
		bad := *idx
		change(&bad)
		b, err := bad.encode()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := putBytes(newBlockS3(t, x.f), baseIndexKey(x.id), b); err != nil {
			t.Fatal(err)
		}
		fh, err := os.Open(x.own)
		if err != nil {
			t.Fatal(err)
		}
		_, err = newBlockS3(t, x.f).PutBlocks(t.Context(), "sandboxes/b/hibernate/rootfs.blocks", fh, BlockOptions{Base: x.image})
		fh.Close()
		if err == nil || !strings.Contains(err.Error(), "does not describe the image") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPutBlocksRefusesKeysWithoutASandbox(t *testing.T) {
	f := newFakeS3(t)
	s := newBlockS3(t, f)
	fh, err := os.Open(sparseFile(t, t.TempDir(), "rootfs", 1<<20, map[int64]int64{0: 1}))
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	for _, key := range []string{"", "rootfs.blocks", "sandboxes/a/rootfs", "sandboxes/a/../b/rootfs.blocks", "/sandboxes/a/x.blocks", "bases/" + strings.Repeat("a", 64) + "/index.blocks"} {
		if _, err := s.PutBlocks(t.Context(), key, fh, BlockOptions{}); err == nil {
			t.Errorf("%q was accepted", key)
		}
	}
	if k := f.keys(""); len(k) != 0 {
		t.Errorf("stored %v", k)
	}
	// A sweep of what is no sandbox's space has nothing to delete.
	if err := putBytes(s, "bases/x/blocks/y", []byte("x")); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"", "bases/x/", "other"} {
		if err := s.Sweep(t.Context(), prefix); err != nil {
			t.Errorf("sweep %q: %v", prefix, err)
		}
	}
	if k := f.keys("bases/"); len(k) != 1 {
		t.Errorf("a sweep deleted an image: %v", k)
	}
}

// Keys that name nothing are refused before a request goes out.
func TestStoresRefuseBadKeys(t *testing.T) {
	f := newFakeS3(t)
	s := NewS3(testS3Config(f, t.TempDir()))
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Put(t.Context(), "keep", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if err := putBytes(s, "keep", []byte("x")); err != nil {
		t.Fatal(err)
	}
	for name, st := range map[string]SnapshotStore{"s3": s, "disk": d} {
		for _, key := range []string{"", "/", ".", "..", "a\x00b"} {
			for op, err := range map[string]error{
				"put":    func() error { _, err := st.Put(t.Context(), key, strings.NewReader("x")); return err }(),
				"get":    func() error { _, err := st.Get(t.Context(), key); return err }(),
				"stat":   func() error { _, err := st.Stat(t.Context(), key); return err }(),
				"delete": st.Delete(t.Context(), key),
				"path":   func() error { _, err := st.(LocalPather).LocalPath(key); return err }(),
			} {
				if err == nil || errors.Is(err, ErrNotFound) {
					t.Errorf("%s: %s of %q: %v", name, op, key, err)
				}
			}
		}
		if rc, err := st.Get(t.Context(), "keep"); err != nil {
			t.Errorf("%s: another object is gone: %v", name, err)
		} else {
			rc.Close()
		}
	}
	for _, err := range []error{
		d.Link("", "x"), d.RemoveTree(""), d.Sync(t.Context(), []string{"/"}),
		func() error { _, err := d.Subtrees(""); return err }(),
	} {
		if err == nil {
			t.Error("the disk store took an empty key")
		}
	}
	if _, err := NewS3(S3Config{Endpoint: f.endpoint, Bucket: "b"}).LocalPath("k"); err == nil {
		t.Error("a local copy without a cache directory")
	}
	if _, err := NewS3(S3Config{Endpoint: "://", Bucket: "b"}).Stat(t.Context(), "k"); err == nil || !strings.Contains(err.Error(), "endpoint") {
		t.Errorf("a bad endpoint: %v", err)
	}
}

// The bucket's name goes in the host when the endpoint wants it there.
func TestVirtualHostRequests(t *testing.T) {
	s := NewS3(S3Config{Endpoint: "http://s3.test/base/", Bucket: "bucket", Prefix: "snap", VirtualHost: true, AccessKey: "a", SecretKey: "s"})
	var got string
	s.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		got = r.Host + r.URL.EscapedPath()
		return answer(r, http.StatusOK, "x"), nil
	})
	if _, err := readAllGet(t, s, "a b/c+d"); err != nil {
		t.Fatal(err)
	}
	if want := "bucket.s3.test/base/snap/a%20b/c%2Bd"; got != want {
		t.Errorf("asked for %s, want %s", got, want)
	}
}

// Specs a typo away from a good one are refused at start, not at the first
// snapshot.
func TestOpenRefusesBadSpecs(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for spec, want := range map[string]string{
		"disk:":                      "needs a directory",
		"disk:" + file + "/x":        "",
		"s3://":                      "needs a bucket",
		"s3://b%zz":                  "bad s3 URL",
		"s3://b?path_style=maybe":    "path_style",
		"s3://b?cache_max_bytes=-1":  "cache_max_bytes",
		"s3://b?part_size=0":         "part_size",
		"s3://b?part_size=x":         "part_size",
		"s3://b?block_size=5000":     "block_size",
		"s3://b?parallel=0":          "parallel",
		"s3://b?pack_size=1":         "pack_size",
		"s3://b?workers=0":           "workers",
		"s3://b?lazy_memory=perhaps": "lazy_memory",
		"gs://bucket":                "unknown store",
	} {
		if s, err := Open(spec, ""); err == nil || s != nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Open(%q) = %v, want %q in it", spec, err, want)
		}
	}
	if _, err := Open("", ""); err == nil {
		t.Error("a store without a place")
	}
	if _, err := Open("s3://b", file); err == nil || !strings.Contains(err.Error(), "cache") {
		t.Errorf("a cache that can't be emptied: %v", err)
	}
	s, err := Open("s3://b/p/?path_style=false&part_size=7&lazy_memory=false&pack_size=0", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := s.(*S3).Config
	if c.PathStyle || !c.VirtualHost || c.PartSize != 7 || !c.NoLazyMemory || c.Prefix != "p" || c.PackSize != -1 {
		t.Errorf("config %+v", c)
	}
	if s.(*S3).LazyMemory() {
		t.Error("lazy_memory=false is not kept")
	}
}

// A part is read the same from a file of the disk store and from blocks.
func TestOpenPartErrors(t *testing.T) {
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenPart(t.Context(), d, "none"); err == nil {
		t.Error("opened a part that isn't there")
	}
	if _, err := OpenPart(t.Context(), d, ""); err == nil {
		t.Error("opened no part")
	}
	if _, err := OpenPart(t.Context(), struct{ SnapshotStore }{d}, "none"); err == nil || !strings.Contains(err.Error(), "local files") {
		t.Errorf("a store without files: %v", err)
	}
	f := newFakeS3(t)
	s := newBlockS3(t, f)
	disk := sparseFile(t, t.TempDir(), "rootfs", 1<<20, map[int64]int64{0: 1, 3: 2})
	putFile(t, s, newManifest(), "sandboxes/a/hibernate/", "rootfs", disk, BlockOptions{})
	part, err := OpenPart(t.Context(), s, "sandboxes/a/hibernate/rootfs.blocks")
	if err != nil {
		t.Fatal(err)
	}
	defer part.Close()
	if _, err := part.ReadAt(make([]byte, 1), -1); err == nil {
		t.Error("read before the start")
	}
	// A block that is gone is an error at its place, the others are read.
	for _, k := range f.keys("sandboxes/a/blocks/") {
		if err := s.Delete(t.Context(), k); err != nil {
			t.Fatal(err)
		}
	}
	b := make([]byte, 3*testBlock)
	if n, err := part.ReadAt(b, testBlock); n != 2*testBlock && err == nil {
		t.Errorf("read %d, %v", n, err)
	}
	if n, err := part.ReadAt(b, 2*testBlock); n != testBlock || !errors.Is(err, ErrNotFound) {
		t.Errorf("read %d, %v; want the hole before the missing block", n, err)
	}
}

// Files that can't be written or read are errors, and leave nothing behind.
func TestDiskErrors(t *testing.T) {
	dir := t.TempDir()
	d, err := NewDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	put := func(key string, r io.Reader) error { _, err := d.Put(ctx, key, r); return err }
	if err := put("a/file", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := NewDisk(filepath.Join(dir, "a/file/x")); err == nil {
		t.Error("a store below a file")
	}
	broken := errors.New("disk I/O error")
	if err := put("a/new", io.MultiReader(strings.NewReader("half"), &brokenReader{broken})); !errors.Is(err, broken) {
		t.Errorf("a broken reader: %v", err)
	}
	if err := put("a/file/below", strings.NewReader("x")); err == nil {
		t.Error("a blob below a blob")
	}
	if err := d.Link("a/file/below", filepath.Join(dir, "a/file")); err == nil {
		t.Error("linked below a blob")
	}
	if err := d.Link("a/other", filepath.Join(dir, "none")); err == nil {
		t.Error("linked a missing file")
	}
	if _, err := d.Stat(ctx, "a/file/below"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("stat below a blob: %v", err)
	}
	if err := d.Delete(ctx, "a"); err == nil {
		t.Error("deleted a directory with blobs")
	}
	if _, err := d.Subtrees("a/file"); err == nil {
		t.Error("the subtrees of a blob")
	}
	if err := d.Sync(ctx, []string{"a/none"}); err == nil {
		t.Error("synced a missing blob")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := d.Sync(cctx, []string{"a/file"}); !errors.Is(err, context.Canceled) {
		t.Errorf("a stopped sync: %v", err)
	}
	if n := countFiles(t, dir); n != 1 {
		t.Errorf("%d files, want the one that was stored", n)
	}
	if n, err := StoredSize(ctx, d, "a/"); err != nil || n <= 0 {
		t.Errorf("stored size %d, %v", n, err)
	}
}

// Reads that a closed or changed file breaks end the copy.
func TestCopyErrors(t *testing.T) {
	dir := t.TempDir()
	src, err := os.Open(sparseFile(t, dir, "src", 1<<20, map[int64]int64{0: 1, 5: 2}))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	newDst := func() *os.File {
		f, err := os.CreateTemp(dir, "dst")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	closed := newDst()
	closed.Close()
	if _, err := CopyFile(newDst(), closed); err == nil {
		t.Error("copied a closed file")
	}
	if _, err := CopyFile(closed, src); err == nil {
		t.Error("copied into a closed file")
	}
	if err := CopyInPieces(newDst(), closed, nil); err == nil {
		t.Error("copied a closed file in pieces")
	}
	stop := errors.New("the sandbox needs the disk")
	big, err := os.Open(sparseFile(t, dir, "big", 32<<20, func() map[int64]int64 {
		m := map[int64]int64{}
		for i := range int64(32 << 20 / testBlock) {
			m[i] = i + 1
		}
		return m
	}()))
	if err != nil {
		t.Fatal(err)
	}
	defer big.Close()
	n := 0
	if err := CopyInPieces(newDst(), big, func() error {
		if n++; n == 2 {
			return stop
		}
		return nil
	}); !errors.Is(err, stop) || n != 2 {
		t.Errorf("wait was called %d times, %v", n, err)
	}
	if HasReflinks(filepath.Join(dir, "none")) {
		t.Error("a missing directory shares data")
	}
	if n := defaultCacheBytes(filepath.Join(dir, "none")); n != fallbackCacheBytes {
		t.Errorf("the cache on an unknown disk gets %d", n)
	}
}

// Hot blocks are advice: a bad list is no list, and a broken bucket no error
// of the restore.
func TestHotBlocksAreOnlyAdvice(t *testing.T) {
	f := newFakeS3(t)
	s := newPackS3(t, f)
	s.Config.PartSize = 1 << 20
	const key = "sandboxes/a/hibernate/mem.blocks"
	for _, bad := range []string{"", "x", `{"format":2,"blocks":[1]}`, `{"format":1,"blocks":[` + strings.Repeat("1,", maxHot) + `1]}`, strings.Repeat(" ", maxHotLen+1)} {
		if err := putBytes(s, "sandboxes/a/"+hotName, []byte(bad)); err != nil {
			t.Fatal(err)
		}
		if b, n := HotBlocks(t.Context(), s, key); b != nil || n != 0 {
			t.Errorf("a bad list of %d bytes gives %d blocks", len(bad), len(b))
		}
	}
	if err := PutHotBlocks(t.Context(), s, "snapshots/x/mem.blocks", testBlock, []int64{1}, nil, 10); err != nil {
		t.Error(err)
	}
	if k := f.keys("snapshots/"); len(k) != 0 {
		t.Errorf("a named snapshot got hot blocks: %v", k)
	}
	if b, _ := HotBlocks(t.Context(), s, "snapshots/x/mem.blocks"); b != nil {
		t.Errorf("got %v", b)
	}
}

// A manifest that is cut or too big is an error, never half a snapshot.
func TestManifestThatCannotBeRead(t *testing.T) {
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"too big": strings.Repeat(" ", maxManifest+1), "not JSON": "{", "empty": "{}",
	} {
		if _, err := d.Put(t.Context(), "p/manifest.json", strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
		if m, err := GetManifest(t.Context(), d, "p/"); err == nil || errors.Is(err, ErrNotFound) || m != nil {
			t.Errorf("%s: %+v, %v", name, m, err)
		}
	}
	if err := PutManifest(t.Context(), d, "p/manifest.json/", newManifest()); err == nil {
		t.Error("a manifest that wasn't stored was reported as stored")
	}
}
