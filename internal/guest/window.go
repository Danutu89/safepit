package guest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/Danutu89/safepit/internal/proto"
)

// Window is some of the lines of a file.
type Window struct {
	Text   []byte `json:"-"`
	Last   int    `json:"last"`   // the last line in Text
	Lines  int    `json:"lines"`  // of the whole file
	Size   int64  `json:"size"`   // of the whole file; -1 for a binary one that doesn't know its own
	Binary bool   `json:"binary"` // then only Size says something
	Full   bool   `json:"full"`   // there were more lines to show, but no room
	// Cut is how long the only line in Text is, if it isn't there whole.
	Cut int64 `json:"cut"`
}

// maxWindow is the most bytes of a file that the guest holds for a Window.
const maxWindow = 1 << 20

// ReadWindow reads lines of a file, from the number from on, as many as fit in
// limit bytes. The guest looks for them and sends no more than that; an older
// one sends the file, and they are looked for here. A read that fails gives a
// CutAnswerError.
func (c *Client) ReadWindow(ctx context.Context, path string, from, lines, limit int) (Window, error) {
	resp, err := c.with(proto.HeaderWindow, fmt.Sprintf("%d,%d,%d", from, lines, limit)).open(ctx, "/v1/files", url.Values{"path": {path}})
	if err != nil {
		return Window{}, err
	}
	f := cutReader{resp.Body}
	defer f.Close()
	h := resp.Header.Get(proto.HeaderWindow)
	if h == "" {
		w, err := ReadWindow(f, from, lines, limit)
		if w.Binary {
			w.Size = resp.ContentLength
		}
		return w, err
	}
	var w Window
	if err := json.Unmarshal([]byte(h), &w); err != nil {
		return w, fmt.Errorf("the lines of a file: %w", err)
	}
	w.Text, err = io.ReadAll(io.LimitReader(f, int64(limit)))
	return w, err
}

// ReadWindow reads all of f and keeps lines of its lines, from the number from
// on, as many as fit in limit bytes. It holds no more than that.
func ReadWindow(f io.Reader, from, lines, limit int) (Window, error) {
	var w Window
	r := bufio.NewReaderSize(f, 64<<10)
	// Like git: text has no NUL near its beginning.
	start, err := r.Peek(8000)
	if err != nil && err != io.EOF {
		return w, err
	}
	if bytes.IndexByte(start, 0) >= 0 {
		w.Binary = true
		return w, nil
	}
	line := 1          // the one being read
	begun := 0         // where it begins in w.Text
	length := int64(0) // of it so far
	w.Last = from - 1
	for {
		piece, err := r.ReadSlice('\n')
		if err != nil && err != io.EOF && !errors.Is(err, bufio.ErrBufferFull) {
			return w, err
		}
		w.Size += int64(len(piece))
		if len(piece) > 0 && length == 0 {
			w.Lines, begun = line, len(w.Text)
		}
		length += int64(len(piece))
		if len(piece) > 0 && line >= from && line-from < lines && !w.Full {
			w.Last = line
			if room := limit - len(w.Text); len(piece) <= room {
				w.Text = append(w.Text, piece...)
			} else if w.Full = true; begun == 0 { // one line is more than fits
				w.Text = append(w.Text, piece[:room]...)
				w.Cut = -1
			} else {
				w.Text, w.Last = w.Text[:begun], line-1
			}
		}
		if err == nil || err == io.EOF { // the line ends
			if w.Cut < 0 && line == w.Last {
				w.Cut = length
			}
			line, length = line+1, 0
		}
		if err == io.EOF {
			return w, nil
		}
	}
}

// sendWindow answers with the lines of f that r asks for, and reports whether it
// does. A file that fits whole is sent as ever, and so is one that doesn't know
// its size, as in /proc.
func sendWindow(w http.ResponseWriter, r *http.Request, f io.Reader, size int64) bool {
	var from, lines, limit int
	if n, _ := fmt.Sscanf(r.Header.Get(proto.HeaderWindow), "%d,%d,%d", &from, &lines, &limit); n != 3 ||
		from < 1 || lines < 1 || limit < 1 || limit > maxWindow || size <= int64(limit) {
		return false
	}
	win, err := ReadWindow(&sizedFile{io.LimitedReader{R: f, N: size}}, from, lines, limit)
	length := len(win.Text)
	if err != nil {
		// Like a whole file that ends too early: an answer without its end.
		win, length = Window{}, 1
	}
	if win.Binary {
		win.Size = size
	}
	about, _ := json.Marshal(win)
	w.Header().Set(proto.HeaderWindow, string(about))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(length))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(win.Text)
	return true
}

// sizedFile is as much of a file as it had when it was opened. One that has
// less by now fails.
type sizedFile struct{ io.LimitedReader }

func (f *sizedFile) Read(p []byte) (int, error) {
	n, err := f.LimitedReader.Read(p)
	if err == io.EOF && f.N > 0 {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}
