package authbundle

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestWire(t *testing.T) {
	at := time.Date(2026, 12, 23, 1, 2, 3, 456789, time.UTC)
	in := proto.AuthBundle{Agent: "claude", Files: map[string]proto.AuthFile{
		"b": {Data: []byte("two\nlines"), ModTime: at},
		"a": {Data: []byte("{}"), ModTime: at.Add(time.Second)},
	}}
	parts, err := Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	wire := bytes.Join(parts, nil)
	out, err := Decode(wire)
	if err != nil || out.Agent != in.Agent || len(out.Files) != 2 {
		t.Fatalf("%+v, %v", out, err)
	}
	for name, f := range in.Files {
		if got := out.Files[name]; !bytes.Equal(got.Data, f.Data) || !got.ModTime.Equal(f.ModTime) {
			t.Errorf("%s: %+v", name, got)
		}
	}
	for _, bad := range []string{
		"", "{}", "SECRET\n", string(wire[:len(wire)-1]), string(wire) + "x",
		`{"agent":"codex","files":[{"name":"a","size":-1}]}` + "\nSECRET",
		`{"agent":"codex","files":[{"name":"a","size":3},{"name":"a","size":3}]}` + "\nSECRET",
		strings.Repeat(" ", maxHeader) + "{}\n",
	} {
		if _, err := Decode([]byte(bad)); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%.60q: %v", bad, err)
		}
	}
	// No files: it only prepares the place.
	parts, _ = Encode(proto.AuthBundle{Agent: "agy"})
	if out, err := Decode(bytes.Join(parts, nil)); err != nil || out.Agent != "agy" || len(out.Files) != 0 {
		t.Errorf("empty: %+v, %v", out, err)
	}
}
