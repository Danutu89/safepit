package guest

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// A file can change between when its size is looked up and when it is read.
func TestWindowOfAFileThatChanges(t *testing.T) {
	const line = "a line\n"
	for name, tc := range map[string]struct {
		has   int // lines, when it is read
		lines int // in the answer; -1: it is cut
	}{
		"stays": {5000, 5000}, "grew": {7000, 5000}, "is shorter": {4000, -1}, "is empty": {0, -1},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !sendWindow(w, r, strings.NewReader(strings.Repeat(line, tc.has)), int64(5000*len(line))) {
				t.Error("no window")
			}
		}))
		c := &Client{Base: srv.URL, HTTP: srv.Client()}
		w, err := c.ReadWindow(t.Context(), "f", 2, 3, 7)
		srv.Close()
		if tc.lines < 0 {
			if cut := (*CutAnswerError)(nil); !errors.As(err, &cut) {
				t.Errorf("%s: %+v, %v, want an answer that is cut", name, w, err)
			}
			continue
		}
		if err != nil || w.Lines != tc.lines || w.Last != 2 || string(w.Text) != line || w.Size != int64(tc.lines*len(line)) {
			t.Errorf("%s: %+v, %v", name, w, err)
		}
	}
}

// Who asks for a file, or for something that makes no sense, gets the file.
func TestNoWindowUnlessAskedFor(t *testing.T) {
	for _, ask := range []string{"", "1", "1,2", "0,5,10", "1,0,10", "1,5,0", "1,5,-3", "x,5,10", "1,5,1048577", "1,5,99999999999999999999", "1,5,100"} {
		r := httptest.NewRequest("GET", "/v1/files", nil)
		if ask != "" {
			r.Header.Set(proto.HeaderWindow, ask)
		}
		w := httptest.NewRecorder()
		if sendWindow(w, r, strings.NewReader(""), 100) || len(w.Header()) > 0 {
			t.Errorf("%q got a window: %v", ask, w.Header())
		}
	}
}
