package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// Small files share a request, as a tar. What is copied and where is decided as
// for one file per request: the tar only has the contents. With a server or a
// sandbox that is older than this each file has its own.

const (
	// cpPackBytes is the most that goes into one tar: more would save no time,
	// and a proxy may refuse a larger body (nginx: 1 MiB, unless told otherwise).
	// Its end takes 1 KiB.
	cpPackBytes = 1<<20 - 1<<10
	// cpPartPacks is how many tars have to be on their way for one that isn't
	// full to wait.
	cpPartPacks = 4
	// cpWriters is how many files of tars are in memory, being written.
	cpWriters = 128
)

// packCost is the most that a file takes in a tar, and its name in a list of
// them, where JSON makes up to six bytes of one.
func packCost(name string, size int64) int64 {
	cost := max(size, 0) + 1024 + 6*int64(len(name)) // a header, and what fills the last block
	if len(name) > 100 || strings.ContainsFunc(name, func(r rune) bool { return r >= 0x80 }) {
		cost += 1024 + 512 // the name has a header and blocks of its own
	}
	return cost
}

// noArchives says whether err may come from a server without archives. It may
// also be about the sandbox or a file: a request for one file then says so.
func noArchives(err error) bool {
	var ae *client.APIError
	return errors.As(err, &ae) && (ae.StatusCode == http.StatusNotFound || ae.StatusCode == http.StatusMethodNotAllowed)
}

// ---- up ----

type upFile struct {
	local, remote string
	size          int64
	mode          os.FileMode
}

type treeUpload struct {
	*cpRequests
	base  string
	c     *client.Client
	id    string
	packs atomic.Bool

	pack     []upFile // waits for more
	packSize int64
}

// probe says whether the sandbox takes archives, by sending one without files.
func (t *treeUpload) probe(ctx context.Context) {
	var empty bytes.Buffer
	_ = tar.NewWriter(&empty).Close()
	t.packs.Store(t.c.WriteArchive(ctx, t.id, empty.Bytes(), 0) == nil)
}

func (t *treeUpload) add(f upFile) {
	if f.size > proto.ArchiveFileSize || !t.packs.Load() {
		t.send([]upFile{f}, f.size)
		return
	}
	cost := packCost(f.remote, f.size)
	if t.packSize+cost > cpPackBytes {
		t.flush()
	}
	t.pack, t.packSize = append(t.pack, f), t.packSize+cost
}

func (t *treeUpload) flush() {
	if len(t.pack) > 0 {
		t.send(t.pack, t.packSize)
	}
	t.pack, t.packSize = nil, 0
}

// send sends files, of size bytes, beside what else is on its way.
func (t *treeUpload) send(files []upFile, size int64) {
	t.take(size)
	if t.ctx.Err() != nil {
		t.give(size)
		return
	}
	go func() {
		defer t.give(size)
		if len(files) > 1 {
			left, err := t.putPack(files)
			if t.stop(err); err != nil {
				return
			}
			files = left
		}
		for _, f := range files {
			if err := t.put(f); err != nil {
				t.stop(err)
				return
			}
		}
	}()
}

func (t *treeUpload) put(f upFile) error {
	data, err := os.ReadFile(f.local)
	if err != nil {
		return err
	}
	return cliError(t.base, t.request(func(ctx context.Context) error {
		return t.c.WriteFile(ctx, t.id, f.remote, data, f.mode)
	}))
}

// putPack sends files as one tar and returns those that have to go alone.
func (t *treeUpload) putPack(files []upFile) (left []upFile, err error) {
	var buf bytes.Buffer
	buf.Grow(cpPackBytes + 1<<10)
	tw, n := tar.NewWriter(&buf), 0
	for _, f := range files {
		data, err := os.ReadFile(f.local)
		if err != nil {
			return nil, err
		}
		if len(data) > proto.ArchiveFileSize { // it grew
			left = append(left, f)
			continue
		}
		if err := tw.WriteHeader(&tar.Header{Name: f.remote, Mode: int64(f.mode), Size: int64(len(data))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
		n++
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	err = t.request(func(ctx context.Context) error {
		return t.c.WriteArchive(ctx, t.id, buf.Bytes(), n)
	})
	if noArchives(err) {
		t.packs.Store(false)
		return files, nil
	}
	return left, cliError(t.base, err)
}

// ---- down ----

// wanted is a file to fetch into a temporary one next to rel.
type wanted struct {
	remote, rel string
	mode        os.FileMode
	size        int64 // as listed
	done        chan fetched
}

func (t *treeDownload) want(files ...*wanted) {
	t.queue.Lock()
	defer t.queue.Unlock()
	for _, f := range files {
		if f.size > proto.ArchiveFileSize || t.noPacks {
			t.alone = append(t.alone, f)
		} else {
			t.small = append(t.small, f)
		}
	}
	for n := len(t.alone) + len(t.small); n > 0 && t.workers < t.limit; n-- {
		t.workers++
		go t.work()
	}
}

// work fetches what is wanted, until nothing is. What a request asks for is
// decided when it may start: until then more has come together.
func (t *treeDownload) work() {
	for {
		t.take(0)
		files := t.next()
		switch len(files) {
		case 0:
		case 1:
			f := files[0]
			tmp, err := t.fetch(f.remote, f.rel, f.mode)
			t.stop(err)
			f.done <- fetched{tmp, err}
		default:
			t.fetchPack(files)
			t.queue.Lock()
			t.packs--
			t.queue.Unlock()
		}
		t.give(0)
		if len(files) == 0 {
			return
		}
	}
}

// next takes from the queue what one request asks for. Small files that don't
// fill a tar wait while a few others are on their way: until one of those is
// here, more has come together.
func (t *treeDownload) next() (files []*wanted) {
	t.queue.Lock()
	defer t.queue.Unlock()
	n, size := 0, int64(0)
	for n < len(t.small) && size <= cpPackBytes {
		size += packCost(t.small[n].remote, t.small[n].size)
		n++
	}
	full := size > cpPackBytes
	if full && n > 1 {
		n--
	}
	switch {
	case n > 0 && (full || t.packs < cpPartPacks):
		files, t.small = t.small[:n:n], t.small[n:]
		if n > 1 {
			t.packs++
		}
	case len(t.alone) > 0:
		files, t.alone = t.alone[:1:1], t.alone[1:]
	default:
		t.workers--
	}
	return files
}

// fetchPack fetches files with one request. The first that the answer doesn't
// have is fetched alone, which says what is wrong with it.
func (t *treeDownload) fetchPack(files []*wanted) {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.remote
	}
	n := 0
	err := t.request(func(ctx context.Context) error {
		body, err := t.c.ReadArchive(ctx, t.id, paths)
		if err != nil {
			return err
		}
		defer body.Close()
		// A tar may have headers without end between two files.
		tr := tar.NewReader(io.LimitReader(body, int64(len(files)+1)*(proto.ArchiveFileSize+16<<10)))
		for n < len(files) {
			h, err := tr.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			// Nothing in the tar says where a file goes: it has to be the next
			// of those that were asked for.
			if h.Typeflag != tar.TypeReg || h.Name != paths[n] || h.Size > proto.ArchiveFileSize {
				return errors.New("the sandbox answered with other files than it was asked for")
			}
			data := make([]byte, h.Size)
			if _, err := io.ReadFull(tr, data); err != nil {
				return err
			}
			t.write(files[n], data)
			n++
		}
		_, err = io.CopyN(io.Discard, body, 4096) // its end, for the connection to be used again
		if err == io.EOF {
			err = nil
		}
		return err
	})
	switch left := files[n:]; {
	case noArchives(err):
		t.queue.Lock()
		t.noPacks, t.alone, t.small = true, slices.Concat(t.alone, t.small), nil
		t.queue.Unlock()
		t.want(left...)
	case err != nil:
		if errors.Is(err, io.ErrUnexpectedEOF) {
			err = fmt.Errorf("cannot reach server at %s: its answer was cut", t.base)
		}
		err = cliError(t.base, err)
		t.stop(err)
		for _, f := range left {
			f.done <- fetched{err: err}
		}
	case len(left) > 0:
		t.queue.Lock()
		t.alone = append(t.alone, left[0])
		t.queue.Unlock()
		t.want(left[1:]...)
	}
}

// write puts data into the temporary file of f, beside others: making a file
// durable takes a while, and those that wait at the same time share it.
func (t *treeDownload) write(f *wanted, data []byte) {
	t.writers <- struct{}{}
	c := t.flush.expect()
	go func() {
		tmp, err := stageRootFile(t.root, f.rel, bytes.NewReader(data), f.mode, t.flush, c)
		c.done()
		<-t.writers
		t.stop(err)
		f.done <- fetched{tmp, err}
	}()
}
