package runtime

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// gvUpperList has the names in upper.tar with what a listing shows of them. A
// bucket would have to send the whole archive for that. It is left out when it
// can't be made or stored, and a snapshot from before it has none.
const gvUpperList = "upper.list"

// What is read of a list, which comes from a store: as it is there, unpacked,
// and of one file. Of a system with more files than that there is no list.
const (
	maxListStored = 32 << 20
	maxListLine   = 64 << 10
)

var maxList = 256 << 20 // less in tests

// errBadList is a list that can't be used. The archive has it all.
var errBadList = errors.New("runtime: bad list of files")

// listedFile is what a listing needs of a tar.Header, as a line of JSON.
type listedFile struct {
	Name     string `json:"n"` // quoted as in Go: it may have any bytes
	Type     byte   `json:"t"`
	Link     string `json:"l,omitempty"` // quoted
	Size     int64  `json:"s,omitempty"`
	Mode     int64  `json:"m"`
	Sec      int64  `json:"d"`
	Nsec     int    `json:"dn,omitempty"`
	Devmajor int64  `json:"a,omitempty"`
	Devminor int64  `json:"i,omitempty"`
	Opaque   string `json:"o,omitempty"`
}

// writeTarList writes the list of the archive r. It jumps over the contents when
// r can seek.
func writeTarList(w io.Writer, r io.Reader) error {
	zw := gzip.NewWriter(&atMost{w, maxListStored})
	lines := &atMost{zw, maxList}
	for tr := tar.NewReader(r); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return zw.Close()
		}
		if err != nil {
			return err
		}
		f := listedFile{Name: strconv.Quote(h.Name), Type: h.Typeflag, Size: h.Size, Mode: h.Mode, Sec: h.ModTime.Unix(), Nsec: h.ModTime.Nanosecond(),
			Devmajor: h.Devmajor, Devminor: h.Devminor, Opaque: h.PAXRecords[opaqueDir]}
		if h.Linkname != "" {
			f.Link = strconv.Quote(h.Linkname)
		}
		b, err := json.Marshal(f)
		if err != nil {
			return err
		}
		if len(b) >= maxListLine {
			return errBadList
		}
		if _, err := lines.Write(append(b, '\n')); err != nil {
			return err
		}
	}
}

// atMost fails instead of writing more than left bytes.
type atMost struct {
	w    io.Writer
	left int
}

func (a *atMost) Write(p []byte) (int, error) {
	if a.left -= len(p); a.left < 0 {
		return 0, errBadList
	}
	return a.w.Write(p)
}

// readTarList gives each the headers that writeTarList saw, or as much of them as
// a listing uses. If anything is wrong with the list the answer is errBadList, and
// what each got before may be wrong too. A listing begins with a pass to the end,
// where the checksum is, and only then believes any of it (layer.learn).
func readTarList(ctx context.Context, list []byte, each func(h *tar.Header) error) error {
	bad := func(err error) error { return fmt.Errorf("%w: %w", errBadList, err) }
	zr, err := gzip.NewReader(bytes.NewReader(list))
	if err != nil {
		return bad(err)
	}
	unpacked := &io.LimitedReader{R: zr, N: int64(maxList) + 1}
	lines := bufio.NewScanner(unpacked)
	lines.Buffer(nil, maxListLine)
	for lines.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var f listedFile
		if err := json.Unmarshal(lines.Bytes(), &f); err != nil {
			return bad(err)
		}
		h := &tar.Header{Typeflag: f.Type, Size: f.Size, Mode: f.Mode, ModTime: time.Unix(f.Sec, int64(f.Nsec)), Devmajor: f.Devmajor, Devminor: f.Devminor}
		if h.Name, err = strconv.Unquote(f.Name); err != nil {
			return bad(err)
		}
		if f.Link != "" {
			if h.Linkname, err = strconv.Unquote(f.Link); err != nil {
				return bad(err)
			}
		}
		if f.Opaque != "" {
			h.PAXRecords = map[string]string{opaqueDir: f.Opaque}
		}
		if err := each(h); err != nil {
			return err
		}
	}
	if err := lines.Err(); err != nil {
		return bad(err)
	}
	if unpacked.N <= 0 {
		return bad(errors.New("too big"))
	}
	return nil
}

// tarList is a list that is stored while its archive is. A snapshot without it is
// as good, only slower to list, so no failure of it counts.
type tarList struct {
	cancel context.CancelFunc
	done   chan struct{}
	key    string // "": it is not in the store
}

func putTarList(ctx context.Context, store snapshot.SnapshotStore, prefix string, write func(io.Writer) error) *tarList {
	l := &tarList{done: make(chan struct{})}
	ctx, l.cancel = context.WithCancel(ctx)
	go func() {
		defer close(l.done)
		// All of it first, or a store that is slow to take it would hold up the
		// archive that it is made of.
		var b bytes.Buffer
		if write(&b) != nil {
			return
		}
		if _, err := store.Put(ctx, prefix+gvUpperList, &b); err == nil {
			l.key = prefix + gvUpperList
		}
	}()
	return l
}

// addTo waits for the list and adds it to the parts of m.
func (l *tarList) addTo(m *snapshot.Manifest) {
	if <-l.done; l.key != "" {
		m.Parts[gvUpperList] = l.key
	}
}

// stop gives up what isn't stored yet. After it nothing is written to the store:
// what is there may be about to be deleted.
func (l *tarList) stop() {
	l.cancel()
	<-l.done
}

// alsoTo writes to w, and to a pipe for as long as somebody reads that.
type alsoTo struct {
	w    io.Writer
	pipe *io.PipeWriter
}

func (t alsoTo) Write(p []byte) (int, error) {
	_, _ = t.pipe.Write(p)
	return t.w.Write(p)
}

// listedFiles is tarFiles with the list of the archive, if that is any good.
func listedFiles(ctx context.Context, store snapshot.SnapshotStore, list, key, below, dir string, limit int) ([]proto.FileEntry, error) {
	if list != "" {
		names, err := getTarList(ctx, store, list)
		if err == nil {
			l := &layer{names: names, below: below, known: map[string]*tar.Header{}}
			var out []proto.FileEntry
			if out, err = l.list(ctx, dir, limit); !errors.Is(err, errBadList) {
				return out, err
			}
		}
		if ctx.Err() != nil {
			return nil, err
		}
	}
	return tarFiles(ctx, store, key, below, dir, limit)
}

func getTarList(ctx context.Context, store snapshot.SnapshotStore, key string) ([]byte, error) {
	rc, err := store.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, maxListStored+1))
	if err == nil && len(b) > maxListStored {
		err = errBadList
	}
	return b, err
}
