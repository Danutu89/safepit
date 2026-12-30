package guest

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
)

// Many small files in one request, as a tar. Each is read and written like one
// of GET and PUT /v1/files: the archive only saves the round trips, so it says
// nothing about links, owners or times.

// handleReadArchive answers with the files of an ArchiveRequest, in its order.
// The archive ends before the first that can't be read, or that is larger than
// ArchiveFileSize: GET /v1/files says what is wrong with it, or has it.
func (s *Server) handleReadArchive(w http.ResponseWriter, r *http.Request) {
	var req proto.ArchiveRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	tw := tar.NewWriter(w)
	buf := make([]byte, proto.ArchiveFileSize+1)
	for _, path := range req.Paths {
		mode, n, err := s.readSmall(path, buf)
		if err != nil || n > proto.ArchiveFileSize {
			break
		}
		if err := tw.WriteHeader(&tar.Header{Name: path, Mode: int64(mode.Perm()), Size: int64(n)}); err != nil {
			break // a name that no tar can have
		}
		if _, err := tw.Write(buf[:n]); err != nil {
			return // the caller is gone
		}
	}
	tw.Close()
}

// readSmall fills buf with a file, and returns how much of it that took.
func (s *Server) readSmall(path string, buf []byte) (os.FileMode, int, error) {
	f, st, err := s.openRegular(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	n, err := io.ReadFull(f, buf)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = nil
	}
	return st.Mode(), n, err
}

// handleWriteArchive writes the files of a tar one after the other, and stops
// at the first that can't be: those before it stay. An entry of mode 0 has the
// mode that a PUT without one gives.
func (s *Server) handleWriteArchive(w http.ResponseWriter, r *http.Request) {
	n, path, err := s.writeArchive(http.MaxBytesReader(w, r.Body, maxFileSize))
	if err != nil {
		if errors.As(err, new(*http.MaxBytesError)) {
			writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("archive is over the %d MiB limit", maxFileSize>>20))
			return
		}
		writeFSErr(w, path, err)
		return
	}
	writeJSON(w, http.StatusOK, proto.ArchiveWritten{Files: n})
}

func (s *Server) writeArchive(body io.Reader) (n int, path string, err error) {
	tr := tar.NewReader(body)
	var size int64 // of the files: a sparse one is more than its part of the body
	for ; ; n++ {
		h, err := tr.Next()
		if err == io.EOF {
			return n, "", nil
		}
		if errors.Is(err, tar.ErrHeader) {
			return n, "", &badFile{"the body is not a tar archive"}
		}
		if err != nil {
			return n, path, err
		}
		if h.Typeflag != tar.TypeReg {
			return n, h.Name, &badFile{fmt.Sprintf("%.256q is not a regular file; an archive has only those", h.Name)}
		}
		if size += h.Size; size > maxFileSize {
			return n, h.Name, &http.MaxBytesError{Limit: maxFileSize}
		}
		var mode *os.FileMode
		if m := os.FileMode(h.Mode) & os.ModePerm; m != 0 {
			mode = &m
		}
		if _, _, err := s.writeFile(h.Name, mode, tr); err != nil {
			return n, h.Name, err
		}
	}
}

// maxBelow is how many entries an answer has besides those of the directory
// that was asked for.
const maxBelow = 10_000

// listBelow adds to the directories among entries, which p has, what is in
// them, those near to p first. Those that don't fit or can't be listed are left
// without: asked for by itself such a one gives the reason.
func (s *Server) listBelow(p string, entries []proto.TreeEntry) {
	type dir struct {
		path    string
		entries []proto.TreeEntry
	}
	left := maxBelow
	for next := []dir{{p, entries}}; len(next) > 0; next = next[1:] {
		for i := range next[0].entries {
			e := &next[0].entries[i]
			// JSON changes a name that isn't UTF-8, so nobody could ask for
			// what is below it.
			if !e.IsDir || !utf8.ValidString(e.Name) {
				continue
			}
			path := filepath.Join(next[0].path, e.Name)
			below, err := s.list(path)
			if err != nil {
				continue
			}
			if left -= len(below); left < 0 {
				return
			}
			e.Entries = below
			next = append(next, dir{path, below})
		}
	}
}
