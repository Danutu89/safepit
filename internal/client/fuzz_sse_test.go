package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// The fuzz targets run their seeds in a normal `go test`. To search:
//
//	go test ./internal/client -run '^$' -fuzz '^FuzzReadSSE$' -fuzztime 10m -parallel 3

// randomReader hands out data in pieces of random sizes, sometimes together
// with the error that ends it, as net/http may.
type randomReader struct {
	data []byte
	end  error
	rng  *rand.Rand
}

func (r *randomReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.end
	}
	n := min(1+r.rng.IntN(1+r.rng.IntN(64)), len(p), len(r.data))
	copy(p, r.data[:n])
	r.data = r.data[n:]
	if len(r.data) == 0 && r.rng.IntN(2) == 0 {
		return n, r.end
	}
	return n, nil
}

func newRandomReader(data []byte, end error, seed uint64) *randomReader {
	return &randomReader{data: data, end: end, rng: rand.New(rand.NewPCG(seed, 1))}
}

func collectSSE(r io.Reader) (events []proto.ExecEvent, err error) {
	err = ReadSSE(r, func(ev proto.ExecEvent) { events = append(events, ev) })
	return events, err
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// How the bytes are split must not change what is read, and a longer stream
// only adds events to those of a shorter one.
func FuzzReadSSE(f *testing.F) {
	for _, s := range []string{
		"event: stdout\ndata: {\"type\":\"stdout\",\"data\":\"hi\"}\n\nevent: exit\ndata: {\"type\":\"exit\",\"exit_code\":3}\n\n",
		": c\r\nevent: stdout\r\ndata: {\"type\":\"stdout\",\r\ndata: \"data\":\"x\"}\r\n\r\n",
		"data: {\"type\":\"exit\"}\r\rdata\n\n",
		"event\ndata:{}\n\n\xef\xbb\xbfdata: {}\n\n",
		"id: 1\nretry: 99999999999999999999\ndata: null\n\ndata: [\n\n",
		"data: {\"type\":\"stdout\",\"data\":\"\xff\xc3\\ud800\"}\n\n",
	} {
		f.Add([]byte(s), uint64(1))
	}
	f.Fuzz(func(t *testing.T, data []byte, seed uint64) {
		whole, wholeErr := collectSSE(bytes.NewReader(data))
		split, splitErr := collectSSE(newRandomReader(data, io.EOF, seed))
		if !reflect.DeepEqual(whole, split) || errText(wholeErr) != errText(splitErr) {
			t.Fatalf("split read differs:\nwhole %+v %v\nsplit %+v %v", whole, wholeErr, split, splitErr)
		}
		if len(data) == 0 {
			return
		}
		cut := data[:int(seed%uint64(len(data)))]
		prefix, cutErr := collectSSE(newRandomReader(cut, io.ErrUnexpectedEOF, seed))
		if cutErr == nil {
			t.Fatalf("a broken connection after %d bytes gave no error", len(cut))
		}
		if len(prefix) > len(whole) || !reflect.DeepEqual(prefix, whole[:len(prefix)]) && len(prefix) > 0 {
			t.Fatalf("events of a cut stream %+v are not the first of %+v", prefix, whole)
		}
	})
}

// What the server's own encoder writes comes back event by event, and a stream
// cut anywhere before its end is an error, never an exit code.
func FuzzExecStream(f *testing.F) {
	f.Add("hi\n", "err\r\n", 3, uint64(7))
	f.Add("\u2028 \x00\x1b[31m", "data: x\n\nevent: exit", 0, uint64(99))
	f.Add("", strings.Repeat("é", 70_000), -1, uint64(1<<40))
	f.Fuzz(func(t *testing.T, a, b string, code int, seed uint64) {
		want := []proto.ExecEvent{
			{Type: "stdout", Data: strings.ToValidUTF8(a, "\ufffd")},
			{Type: "stderr", Data: strings.ToValidUTF8(b, "\ufffd")},
			{Type: "exit", ExitCode: code},
		}
		var stream bytes.Buffer
		for _, ev := range want {
			j, err := json.Marshal(ev)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&stream, "event: %s\ndata: %s\n\n", ev.Type, j)
		}
		run := func(data []byte, end error) (events []proto.ExecEvent, exit int, err error) {
			c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
				return fakeResponse(r, 200, nil, newRandomReader(data, end, seed)), nil
			})
			exit, err = c.ExecStream(context.Background(), "sb1", proto.ExecRequest{Shell: "x"}, func(ev proto.ExecEvent) {
				events = append(events, ev)
			})
			return events, exit, err
		}
		got, exit, err := run(stream.Bytes(), io.EOF)
		if err != nil || exit != code || !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v exit=%d err=%v, want %+v", got, exit, err, want)
		}
		// The blank line that ends the exit event is the last byte.
		cut := stream.Bytes()[:int(seed%uint64(stream.Len()-1))]
		for _, end := range []error{io.EOF, io.ErrUnexpectedEOF} {
			got, exit, err := run(cut, end)
			if err == nil || exit != -1 {
				t.Fatalf("stream cut after %d bytes (%v): exit=%d err=%v", len(cut), end, exit, err)
			}
			if len(got) > 2 || !reflect.DeepEqual(got, append([]proto.ExecEvent(nil), want[:len(got)]...)) {
				t.Fatalf("cut stream events: %+v", got)
			}
		}
	})
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

type repeatReader struct{ piece string }

func (r repeatReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		n += copy(p[n:], r.piece)
	}
	return n, nil
}

// A server that never ends an event must not fill the memory.
func TestReadSSEBoundsOneEvent(t *testing.T) {
	for name, stream := range map[string]io.Reader{
		"one line":   io.MultiReader(strings.NewReader("data: "), repeatReader{"x"}),
		"comment":    io.MultiReader(strings.NewReader(":"), repeatReader{"x"}),
		"data lines": repeatReader{"data: xxxxxxxxxxxxxxxxxxxxxxxxx\n"},
	} {
		t.Run(name, func(t *testing.T) {
			cr := &countingReader{r: io.LimitReader(stream, 4*maxEventBytes)}
			err := ReadSSE(cr, nil)
			if err == nil || !strings.Contains(err.Error(), "too large") {
				t.Fatalf("err = %v after %d bytes", err, cr.n)
			}
			if cr.n > 2*maxEventBytes {
				t.Fatalf("read %d bytes before giving up", cr.n)
			}
		})
	}
}

// failOnce gives its error once; reading again gives another one, as a
// closed connection does.
type failOnce struct {
	data string
	err  error
}

func (r *failOnce) Read(p []byte) (int, error) {
	if r.data != "" {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	err := r.err
	r.err = io.ErrClosedPipe
	return 0, err
}

// The first read error is the one that says why the stream ended.
func TestReadSSEKeepsTheFirstError(t *testing.T) {
	for _, data := range []string{"", "d", ":\n", "data: {}"} {
		err := ReadSSE(&failOnce{data: data, err: context.Canceled}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("after %q: %v", data, err)
		}
	}
}
