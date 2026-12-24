package authbundle

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// MaxWire bounds a bundle on its way to or from a guest.
const MaxWire = 512 << 10

// maxHeader bounds the line before the files.
const maxHeader = 8 << 10

type wireHeader struct {
	Agent string     `json:"agent"`
	Files []wireFile `json:"files"`
}

type wireFile struct {
	Name    string    `json:"name"`
	Size    int       `json:"size"`
	ModTime time.Time `json:"mod_time"`
}

// Encode is a bundle between a guest and its node: a line of JSON that says
// what follows, then the files as they are. The parts have the files' own
// bytes, not copies: a guest has to know every place where a session was, to
// clear it.
func Encode(b proto.AuthBundle) ([][]byte, error) {
	h := wireHeader{Agent: b.Agent, Files: []wireFile{}}
	parts := [][]byte{nil}
	for _, name := range slices.Sorted(maps.Keys(b.Files)) {
		f := b.Files[name]
		h.Files = append(h.Files, wireFile{Name: name, Size: len(f.Data), ModTime: f.ModTime})
		parts = append(parts, f.Data)
	}
	line, err := json.Marshal(h)
	parts[0] = append(line, '\n')
	return parts, err
}

// Decode reads what Encode made. The files are parts of data, not copies. The
// errors never have anything of the content.
func Decode(data []byte) (proto.AuthBundle, error) {
	bad := errors.New("not an agent session")
	end := bytes.IndexByte(data[:min(len(data), maxHeader)], '\n')
	if end < 0 {
		return proto.AuthBundle{}, bad
	}
	var h wireHeader
	if json.Unmarshal(data[:end], &h) != nil {
		return proto.AuthBundle{}, bad
	}
	b := proto.AuthBundle{Agent: h.Agent, Files: map[string]proto.AuthFile{}}
	data = data[end+1:]
	for _, f := range h.Files {
		if _, twice := b.Files[f.Name]; twice || f.Size < 0 || f.Size > len(data) {
			return proto.AuthBundle{}, bad
		}
		b.Files[f.Name] = proto.AuthFile{Data: data[:f.Size:f.Size], ModTime: f.ModTime}
		data = data[f.Size:]
	}
	if len(data) != 0 {
		return proto.AuthBundle{}, bad
	}
	return b, nil
}
