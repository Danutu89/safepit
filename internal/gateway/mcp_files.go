package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
)

const (
	mcpFileLines   = 2000 // of a file in one answer, unless limit says otherwise
	mcpListEntries = 500  // of a directory in one answer
	// mcpLinePart is how much of a long line a command reads on with. It has to
	// fit in an answer of exec with a character cut at its end, each byte of which
	// becomes three; characters of the same size aren't cut at all.
	mcpLinePart = 9000
	maxEditSize = 8 << 20 // of a file that edit_file changes, which the gateway holds
)

var editFileTool = mcpTool{
	Name:        "edit_file",
	Description: "Replace text in a file. old_string must match exactly, and only once unless replace_all is set.",
	InputSchema: strictObj(map[string]any{
		"path":        str(""),
		"old_string":  str(""),
		"new_string":  str(""),
		"replace_all": yesNo(""),
	}, "path", "old_string", "new_string"),
}

// ---- read_file ----

// readFileTool shows a part of a file, which goes through here in pieces
// whatever its size.
func (s *Server) readFileTool(ctx context.Context, nc *nodeConn, gc *guest.Client, a toolArgs) (string, bool) {
	path, from, lines := a.Path, 1, mcpFileLines
	if a.Offset != nil {
		from = int(*a.Offset)
	}
	if a.Limit != nil {
		lines = *a.Limit
	}
	switch {
	case path == "":
		return "path is required", true
	case from < 1:
		return "offset is a line number, from 1 on", true
	case lines < 1:
		return "limit must be at least 1", true
	}
	f, size, err := gc.OpenFile(ctx, path)
	if err != nil {
		return fileErr(ctx, nc, path, err), true
	}
	defer f.Close()
	w, err := readWindow(f, from, lines, mcpMaxText)
	if err != nil {
		return fileErr(ctx, nc, path, err), true
	}
	if w.binary {
		return fmt.Sprintf("%s is a binary file (%s), so its content isn't shown; use exec to look into it, for example with file, strings or xxd", path, sizeText(size)), true
	}
	return w.show(path, from, a.Limit != nil)
}

// window is some of the lines of a file.
type window struct {
	text   []byte
	last   int // the last line in text
	lines  int // of the whole file
	size   int64
	binary bool // then the rest says nothing
	full   bool // there were more lines to show, but no room
	// cut is how long the only line in text is, if it isn't there whole.
	cut int64
}

// readWindow reads all of f and keeps lines of its lines, from the number from
// on, as many as fit in limit bytes. It holds no more than that.
func readWindow(f io.Reader, from, lines, limit int) (window, error) {
	var w window
	r := bufio.NewReaderSize(f, 64<<10)
	// Like git: text has no NUL near its beginning.
	start, err := r.Peek(8000)
	if err != nil && err != io.EOF {
		return w, err
	}
	if bytes.IndexByte(start, 0) >= 0 {
		w.binary = true
		return w, nil
	}
	line := 1          // the one being read
	begun := 0         // where it begins in w.text
	length := int64(0) // of it so far
	w.last = from - 1
	for {
		piece, err := r.ReadSlice('\n')
		if err != nil && err != io.EOF && !errors.Is(err, bufio.ErrBufferFull) {
			return w, err
		}
		w.size += int64(len(piece))
		if len(piece) > 0 && length == 0 {
			w.lines, begun = line, len(w.text)
		}
		length += int64(len(piece))
		if len(piece) > 0 && line >= from && line-from < lines && !w.full {
			w.last = line
			if room := limit - len(w.text); len(piece) <= room {
				w.text = append(w.text, piece...)
			} else if w.full = true; begun == 0 { // one line is more than fits
				w.text = append(w.text, piece[:room]...)
				w.cut = -1
			} else {
				w.text, w.last = w.text[:begun], line-1
			}
		}
		if err == nil || err == io.EOF { // the line ends
			if w.cut < 0 && line == w.last {
				w.cut = length
			}
			line, length = line+1, 0
		}
		if err == io.EOF {
			return w, nil
		}
	}
}

// show is the answer of read_file: the text and, when it isn't the whole file,
// what it is and how to go on. asked is whether the caller said how many lines.
func (w window) show(path string, from int, asked bool) (string, bool) {
	if w.lines == 0 {
		return "[" + path + " is empty]", false
	}
	if from > w.lines {
		return fmt.Sprintf("%s has only %d lines", path, w.lines), true
	}
	text := string(w.text)
	if w.cut > 0 {
		text = text[:wholeRunes(text)]
	}
	var notes []string
	switch {
	case w.cut > 0:
		notes = append(notes, fmt.Sprintf("line %d of %d is %d bytes long, and only its first %d are here; read on with exec: sed -n %dp %s | tail -c +%d | head -c %d",
			w.last, w.lines, w.cut, len(text), w.last, shellPath(path), len(text)+1, mcpLinePart))
	case from > 1 || w.last < w.lines:
		notes = append(notes, fmt.Sprintf("lines %d-%d of %d, %s in all", from, w.last, w.lines, sizeText(w.size)))
	}
	if w.last < w.lines {
		next := fmt.Sprintf("go on with offset=%d", w.last+1)
		if w.cut == 0 && (w.full || !asked) {
			next += ", or find a line with grep -n"
		}
		notes = append(notes, next)
	}
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "\ufffd")
		notes = append(notes, "not all of it is UTF-8: \ufffd stands for the other bytes")
	}
	if len(notes) == 0 {
		return text, false
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + "[" + strings.Join(notes, "; ") + "]", false
}

// ---- edit_file ----

// editFileTool changes the bytes of old_string and no others. The guest puts
// the new file in the place of the old one at once, so nobody sees a half.
func (s *Server) editFileTool(ctx context.Context, nc *nodeConn, gc *guest.Client, a toolArgs) (string, bool) {
	switch {
	case a.Path == "":
		return "path is required", true
	case a.OldString == "":
		return "old_string is empty; write_file makes a file or replaces all of it", true
	case a.OldString == a.NewString:
		return "old_string and new_string are the same", true
	}
	f, size, err := gc.OpenFile(ctx, a.Path)
	if err != nil {
		return fileErr(ctx, nc, a.Path, err), true
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxEditSize+1))
	if err != nil {
		return fileErr(ctx, nc, a.Path, err), true
	}
	if len(data) > maxEditSize {
		return fmt.Sprintf("%s is too large for edit_file (%s, at most %d MiB); use exec, for example with sed", a.Path, sizeText(size), maxEditSize>>20), true
	}
	old := []byte(a.OldString)
	n := bytes.Count(data, old)
	first := bytes.Index(data, old)
	if n == 1 && bytes.Contains(data[first+1:], old) {
		n = 2 // they overlap
	}
	switch {
	case n == 0:
		return a.Path + ": " + noMatch(data, a.OldString), true
	case n > 1 && !a.ReplaceAll:
		return fmt.Sprintf("%s: old_string is there %d times, first on line %d; add lines around it until it is there once, or set replace_all=true",
			a.Path, n, lineOf(data, first)), true
	}
	n = 1
	if a.ReplaceAll {
		n = bytes.Count(data, old)
	}
	if grown := len(data) + n*(len(a.NewString)-len(old)); grown > maxEditSize {
		return fmt.Sprintf("%s would be over %d MiB; use exec for that", a.Path, maxEditSize>>20), true
	}
	if err := gc.WriteFile(ctx, a.Path, bytes.Replace(data, old, []byte(a.NewString), n)); err != nil {
		return fileErr(ctx, nc, a.Path, err), true
	}
	if n > 1 {
		return fmt.Sprintf("replaced %d times in %s, first on line %d", n, a.Path, lineOf(data, first)), false
	}
	return fmt.Sprintf("replaced once in %s, on line %d", a.Path, lineOf(data, first)), false
}

func lineOf(data []byte, at int) int { return 1 + bytes.Count(data[:at], []byte("\n")) }

// noMatch says why old_string may not be in data: what a model can't see in
// what read_file showed it.
func noMatch(data []byte, old string) string {
	const not = "old_string is not in the file"
	switch {
	case strings.Contains(old, "\ufffd") && !utf8.Valid(data):
		return not + ": its \ufffd stands for bytes that aren't UTF-8; leave them out of old_string"
	case !strings.Contains(old, "\r") && strings.Contains(old, "\n") && bytes.Contains(data, []byte(strings.ReplaceAll(old, "\n", "\r\n"))):
		return not + " with these line breaks: the file has \\r\\n, so write them so in old_string and new_string"
	case strings.TrimSpace(old) != "" && bytes.Contains(data, []byte(strings.TrimSpace(old))):
		return not + ", but it is without the spaces and line breaks around it; give those as they are in the file"
	}
	return not + "; read_file shows what it has now, and every space and line break counts"
}

// ---- list_files ----

func (s *Server) listFilesTool(ctx context.Context, nc *nodeConn, gc *guest.Client, path string) (string, bool) {
	if path == "" {
		path = "."
	}
	list, all, err := gc.ListFirst(ctx, path, mcpListEntries)
	if err != nil {
		return fileErr(ctx, nc, path, err), true
	}
	return listText(list, all), false
}

func listText(list []proto.FileEntry, all int) string {
	if all == 0 {
		return "[the directory is empty]"
	}
	var b strings.Builder
	shown := 0
	for _, e := range list {
		kind := "f"
		if e.IsDir {
			kind = "d"
		}
		line := fmt.Sprintf("%s %10d %s\n", kind, e.Size, e.Path)
		if b.Len()+len(line) > mcpMaxText {
			break
		}
		b.WriteString(line)
		shown++
	}
	if shown < all {
		fmt.Fprintf(&b, "[only the first %d of %d entries; use exec for the rest, for example with ls or find]\n", shown, all)
	}
	return b.String()
}
