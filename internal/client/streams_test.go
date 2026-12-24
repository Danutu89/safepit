package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// The files hold recorded exec streams with what a client must make of them:
// one written by hand, one by TestWriteStreams (150 streams, seed 1). The Go
// client and both SDKs are tested on the same files.
//
// Two things are left out, because no gateway writes them and the languages'
// JSON readers disagree: exit codes that are not plain integers within 53 bits
// (1e2, 3.0) and keys in another case ("Type").
var streamFiles = []string{
	"../../sdk/testdata/exec-streams.json",
	"../../sdk/testdata/exec-streams-random.json",
}

type streamCase struct {
	Name   string            `json:"name"`
	Stream string            `json:"stream"` // base64
	Events []proto.ExecEvent `json:"events"`
	Exit   *int              `json:"exit"`  // the exit code, if there is one
	Error  bool              `json:"error"` // the client must fail after the events
}

// One broken character may become one U+FFFD or several.
var replacementRun = regexp.MustCompile("\ufffd+")

func readStream(t testing.TB, data []byte, seed uint64) streamCase {
	c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
		return fakeResponse(r, 200, nil, newRandomReader(data, io.EOF, seed)), nil
	})
	got := streamCase{Stream: base64.StdEncoding.EncodeToString(data), Events: []proto.ExecEvent{}}
	exit, err := c.ExecStream(context.Background(), "sb1", proto.ExecRequest{Shell: "x"}, func(ev proto.ExecEvent) {
		ev.Data = replacementRun.ReplaceAllString(ev.Data, "\ufffd")
		got.Events = append(got.Events, ev)
	})
	if got.Error = err != nil; !got.Error {
		got.Exit = &exit
	}
	return got
}

func TestRecordedStreams(t *testing.T) {
	for _, file := range streamFiles {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var cases []streamCase
		if err := json.Unmarshal(raw, &cases); err != nil {
			t.Fatal(err)
		}
		if len(cases) < 50 {
			t.Fatalf("only %d recorded streams in %s", len(cases), file)
		}
		for i, want := range cases {
			data, err := base64.StdEncoding.DecodeString(want.Stream)
			if err != nil {
				t.Fatal(err)
			}
			got := readStream(t, data, uint64(i))
			got.Name = want.Name
			a, _ := json.Marshal(got)
			b, _ := json.Marshal(want)
			if !bytes.Equal(a, b) {
				t.Errorf("%s: %q\n got %s\nwant %s", want.Name, data, a, b)
			}
		}
	}
}

// randomStream glues together pieces that are often nearly right. A key never
// comes twice in an object: the languages' JSON readers disagree on those.
func randomStream(rng *rand.Rand) []byte {
	pick := func(from ...string) string { return from[rng.IntN(len(from))] }
	value := func() string {
		return pick(`"a"`, `"é\n"`, `""`, `"\ud83d\ude00"`, `"\ud800"`, `"\udc00x"`, `"`+"\xff"+`"`, `"`+"\xe2\x82"+`"`,
			"\"\u2028\ufeff\"", `"\u0000"`, `"exit"`, "null", "0", "7", "-1", "255", "-0", "1.5", "true", "{}", "[]", "NaN", "Infinity", "01", `"`+strings.Repeat("x", rng.IntN(3000))+`"`)
	}
	object := func() string {
		if rng.IntN(25) == 0 {
			return pick("null", "[]", `"exit"`, "3", "{", "", "{}", "{} {}", "{}x", "\ufeff{}", `{"type":"stdout","data":"a"}}`,
				strings.Repeat("[", 3)+strings.Repeat("]", 3), `{"a":`+strings.Repeat("[", 60)+strings.Repeat("]", 60)+`}`)
		}
		var fields []string
		if rng.IntN(8) > 0 {
			kind := `"` + pick("stdout", "stderr", "error", "stdout", "stderr", "exit") + `"`
			if rng.IntN(20) == 0 {
				kind = pick(`""`, `"ping"`, `"Exit"`)
			}
			if rng.IntN(30) == 0 {
				kind = value()
			}
			fields = append(fields, `"type":`+kind)
		}
		if rng.IntN(5) > 0 {
			text := pick(`"out\r\n"`, `"é€😀"`, `"\ud83d\ude00"`, `"data: {}\n\n"`)
			if rng.IntN(6) == 0 {
				text = value()
			}
			fields = append(fields, `"data":`+text)
		}
		if rng.IntN(3) == 0 {
			code := strconv.Itoa(rng.IntN(300) - 2)
			if rng.IntN(8) == 0 {
				code = value()
			}
			fields = append(fields, `"exit_code":`+code)
		}
		if rng.IntN(8) == 0 {
			fields = append(fields, `"`+pick("more", "Data ", "__proto__", "constructor")+`":`+value())
		}
		rng.Shuffle(len(fields), func(i, j int) { fields[i], fields[j] = fields[j], fields[i] })
		return "{" + strings.Join(fields, pick(",", ",", ",", " , ", ",\t")) + "}"
	}
	var b bytes.Buffer
	if rng.IntN(10) == 0 {
		b.WriteString(pick("\ufeff", "\ufeff\ufeff", "\n", "\r", "\xef\xbb"))
	}
	ends := []string{"\n", "\r\n", "\r"}
	end := pick(ends...)
	line := func(s string) {
		if rng.IntN(20) == 0 {
			end = pick(ends...)
		}
		b.WriteString(s + end)
	}
	for range 1 + rng.IntN(6) {
		if rng.IntN(3) > 0 {
			line(pick("event: ", "event: ", "event:", "event:  ", "event", "Event: ") + pick("stdout", "stderr", "exit", "error", "ping", ""))
		}
		if rng.IntN(8) == 0 {
			line(pick(": note", ":", "id: 1", "id: \x00", "retry: 5", "retry: "+strings.Repeat("9", 5000), "retry: ٣", "x", " data: {}", "\ufeffdata: {}", "data"))
		}
		obj := object()
		if cut := rng.IntN(len(obj) + 1); rng.IntN(20) == 0 {
			line("data: " + obj[:cut])
			obj = obj[cut:]
		}
		line(pick("data: ", "data: ", "data:") + obj)
		if rng.IntN(15) > 0 {
			line("")
		}
	}
	if rng.IntN(3) > 0 {
		line("event: exit")
		line(fmt.Sprintf(`data: {"type":"exit","exit_code":%d}`, rng.IntN(256)))
		line("")
	}
	out := b.Bytes()
	if rng.IntN(5) == 0 {
		out = out[:rng.IntN(len(out)+1)]
	}
	return out
}

// TestWriteStreams records new random streams with this client's reading of
// them, for the SDKs' tests: SAFEPIT_WRITE_STREAMS=<file>,<count>,<seed>.
func TestWriteStreams(t *testing.T) {
	args := strings.Split(os.Getenv("SAFEPIT_WRITE_STREAMS"), ",")
	if len(args) != 3 {
		t.Skip("set SAFEPIT_WRITE_STREAMS=<file>,<count>,<seed>")
	}
	count, err1 := strconv.Atoi(args[1])
	seed, err2 := strconv.ParseUint(args[2], 10, 64)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	var cases []streamCase
	for i := range count {
		data := randomStream(rand.New(rand.NewPCG(seed, uint64(i))))
		c := readStream(t, data, uint64(i))
		c.Name = fmt.Sprintf("random %d/%d", seed, i)
		cases = append(cases, c)
	}
	if err := writeStreams(args[0], cases); err != nil {
		t.Fatal(err)
	}
}

func writeStreams(file string, cases []streamCase) error {
	var b bytes.Buffer
	b.WriteString("[\n")
	for i, c := range cases {
		j, err := json.Marshal(c)
		if err != nil {
			return err
		}
		b.Write(j)
		if i < len(cases)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("]\n")
	return os.WriteFile(file, b.Bytes(), 0o644)
}
