package ptywire

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestUpgradeAndDial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("X-Sent") != "yes" {
			t.Errorf("request %s %v", r.Method, r.Header)
		}
		c, err := Upgrade(w, r, Protocol)
		if err != nil {
			return
		}
		defer c.Close()
		f, err := Read(c)
		if err != nil || f.Type != Start || !strings.Contains(string(f.Data), `"top"`) {
			t.Errorf("first frame %+v, %v", f, err)
		}
		_ = Write(c, ExitFrame(7))
	}))
	defer srv.Close()
	h := http.Header{"X-Sent": {"yes"}}
	c, err := Dial(t.Context(), &http.Transport{}, srv.URL, h, Protocol)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start, err := StartFrame(proto.PTYStartRequest{Shell: "top"})
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(c, start); err != nil {
		t.Fatal(err)
	}
	f, err := Read(c)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := f.Code(); code != 7 || err != nil {
		t.Errorf("exit %d, %v", code, err)
	}
	if len(h) != 1 {
		t.Errorf("Dial changed the headers of its caller: %v", h)
	}

	// The other protocol is refused, and the answer says which one it wants.
	var se *StatusError
	if _, err := Dial(t.Context(), &http.Transport{}, srv.URL, h, TCPProtocol); !errors.As(err, &se) || se.Error() != "pty: 426 Upgrade Required" {
		t.Fatalf("the other protocol: %v", err)
	}
	defer se.Response.Body.Close()
	if b, _ := io.ReadAll(se.Response.Body); se.Response.Header.Get("Upgrade") != Protocol || !strings.Contains(string(b), Protocol) {
		t.Errorf("answer %v %q", se.Response.Header, b)
	}
}

func TestUpgradeWithoutAConnection(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Header.Set("Upgrade", Protocol)
	w := httptest.NewRecorder() // has none to hand over
	if _, err := Upgrade(w, r, Protocol); err == nil || w.Code != http.StatusInternalServerError {
		t.Errorf("%d, %v", w.Code, err)
	}
}

func TestDialRefuses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := Upgrade(w, r, r.Header.Get("Upgrade")); err == nil {
			c.Close()
		}
	}))
	defer srv.Close()
	wrong := roundTripper(func(r *http.Request) (*http.Response, error) {
		r.Header.Set("Upgrade", "something-else")
		return (&http.Transport{}).RoundTrip(r)
	})
	if _, err := Dial(t.Context(), wrong, srv.URL, nil, Protocol); err == nil || !strings.Contains(err.Error(), "did not upgrade") {
		t.Errorf("a 101 to another protocol: %v", err)
	}
	if _, err := Dial(t.Context(), wrong, "http://[", nil, Protocol); err == nil {
		t.Error("dialed what is no URL")
	}
	srv.Close()
	if _, err := Dial(t.Context(), &http.Transport{}, srv.URL, nil, Protocol); err == nil {
		t.Error("dialed a server that is gone")
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSizeAndCodeOfOtherFrames(t *testing.T) {
	for _, f := range []Frame{{Stdin, make([]byte, 4)}, {Resize, make([]byte, 3)}, {Exit, nil}} {
		if _, _, err := f.Size(); err == nil {
			t.Errorf("%+v has a size", f)
		}
		if _, err := f.Code(); err == nil {
			t.Errorf("%+v has an exit code", f)
		}
	}
}
