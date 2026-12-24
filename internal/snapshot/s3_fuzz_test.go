package snapshot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fuzzS3(t *testing.T, rt http.RoundTripper) *S3 {
	s := NewS3(S3Config{Endpoint: "http://s3.test", Bucket: "b", Prefix: "snap",
		AccessKey: "a", SecretKey: "s", CacheDir: t.TempDir(), PartSize: 8})
	s.client.Transport = rt
	s.retryWait, s.stall = 0, 5*time.Second
	return s
}

func answer(r *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}
}

// rootName is the name of an XML document's first element.
func rootName(doc string) string {
	d := xml.NewDecoder(strings.NewReader(doc))
	for {
		tok, err := d.Token()
		if err != nil {
			return ""
		}
		if el, ok := tok.(xml.StartElement); ok {
			return el.Name.Local
		}
	}
}

// FuzzS3List gives List whatever pages an endpoint (or a proxy before it)
// may answer with. What it returns is deleted by DeleteSnapshotPrefix, so it
// never names an object that was not asked for, and an answer that is not a
// list is an error, not "nothing there".
func FuzzS3List(f *testing.F) {
	page := func(truncated, next string, keys ...string) string {
		s := "<ListBucketResult><IsTruncated>" + truncated + "</IsTruncated><NextContinuationToken>" + next + "</NextContinuationToken>"
		for _, k := range keys {
			s += "<Contents><Key>" + k + "</Key><Size>3</Size><LastModified>2026-01-02T03:04:05Z</LastModified></Contents>"
		}
		return s + "</ListBucketResult>"
	}
	const own = "snap/sandboxes/x/"
	f.Add(page("false", "", own+"mem", own+"manifest.json"), "", "", "sandboxes/x/")
	f.Add(page("true", "B", own+"a"), page("true", "A", own+"b"), page("true", "C", own+"c"), "sandboxes/x/")
	f.Add(page("false", "", "snap/sandboxes/y/mem"), "", "", "sandboxes/x/")
	f.Add(page("false", "", own+"../y/mem"), "", "", "sandboxes/x/")
	f.Add(page("false", "", "sandboxes/x/mem", "other/mem"), "", "", "")
	f.Add("<Error><Code>AccessDenied</Code></Error>", "", "", "sandboxes/x/")
	f.Add("<html><body>Welcome to nginx</body></html>", "", "", "sandboxes/x/")
	f.Add(page("true", ""), "", "", "sandboxes/x/")
	f.Add(page("false", "", own+"mem")[:60], "", "", "sandboxes/x/")
	f.Fuzz(func(t *testing.T, p1, p2, p3, prefix string) {
		pages := []string{p1, p2, p3}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sent := 0
		s := fuzzS3(t, roundTrip(func(r *http.Request) (*http.Response, error) {
			if sent++; sent > 50 {
				cancel()
				return nil, errors.New("too many requests")
			}
			return answer(r, 200, pages[(sent-1)%3]), nil
		}))
		infos, err := s.List(ctx, prefix)
		if sent > 50 {
			t.Fatal("List never ends")
		}
		if err != nil {
			if len(infos) != 0 {
				t.Fatalf("an error and a list: %v, %v", infos, err)
			}
			return
		}
		for i := range sent {
			if name := rootName(pages[i%3]); name != "ListBucketResult" {
				t.Fatalf("a <%s> document was read as a list", name)
			}
		}
		for _, in := range infos {
			if clean, err := cleanObjectKey(in.Key); err != nil || clean != in.Key {
				t.Fatalf("List returned %q, which every other call takes for %q (%v)", in.Key, clean, err)
			}
			if !strings.HasPrefix(in.Key, strings.TrimPrefix(prefix, "/")) {
				t.Fatalf("List(%q) returned %q", prefix, in.Key)
			}
			if in.Size < 0 {
				t.Fatalf("size %d", in.Size)
			}
		}
	})
}

// rawConns is a transport whose connections answer each request with the next
// of answers, byte for byte, then close.
func rawConns(answers ...[]byte) http.RoundTripper {
	next := make(chan []byte, len(answers))
	for _, a := range answers {
		next <- a
	}
	return &http.Transport{DisableKeepAlives: true, DialContext: func(context.Context, string, string) (net.Conn, error) {
		var raw []byte
		select {
		case raw = <-next:
		default:
			return nil, errors.New("no more answers")
		}
		c, srv := net.Pipe()
		go func() {
			defer srv.Close()
			if req, err := http.ReadRequest(bufio.NewReader(srv)); err == nil {
				io.Copy(io.Discard, req.Body)
				srv.Write(raw)
			}
		}()
		return c, nil
	}}
}

// FuzzS3Download restores an object from whatever bytes the endpoint sends. A
// blob is the memory or the disk of a sandbox: a part of one must never pass
// for the whole.
func FuzzS3Download(f *testing.F) {
	head := "HTTP/1.1 200 OK\r\nContent-Length: 6\r\nETag: \"v1\"\r\n\r\n"
	f.Add([]byte(head), []byte(head+"memory"))
	f.Add([]byte(head), []byte(head+"mem"))
	f.Add([]byte(head), []byte("HTTP/1.1 200 OK\r\nETag: \"v1\"\r\n\r\nmem"))
	f.Add([]byte(head), []byte("HTTP/1.0 200 OK\r\n\r\nmem"))
	f.Add([]byte(head), []byte("HTTP/2.0 200 OK\r\n\r\nmem"))
	f.Add([]byte(head), []byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n6\r\nmemory\r\n0\r\n\r\n"))
	f.Add([]byte(head), []byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n6\r\nmemory\r\n"))
	f.Add([]byte(head), []byte("HTTP/1.1 206 Partial Content\r\nContent-Range: bytes 0-2/6\r\nContent-Length: 3\r\n\r\nmem"))
	f.Add([]byte(head), []byte("HTTP/1.1 204 No Content\r\n\r\n"))
	f.Add([]byte("HTTP/1.1 200 OK\r\n\r\n"), []byte(head+"memory"))
	f.Add([]byte(head), []byte("HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n"))
	f.Add([]byte(head), []byte("HTTP/1.1 307 Temporary Redirect\r\nLocation: http://elsewhere.test/\r\nContent-Length: 0\r\n\r\n"))
	f.Fuzz(func(t *testing.T, stat, get []byte) {
		if len(get) > 1<<16 {
			return
		}
		s := fuzzS3(t, rawConns(stat, get))
		s.stall = 300 * time.Millisecond
		path, err := s.LocalPath("sandboxes/x/mem")
		left := map[string]int64{}
		filepath.WalkDir(s.Config.CacheDir, func(p string, d fs.DirEntry, _ error) error {
			if d != nil && !d.IsDir() {
				fi, _ := d.Info()
				left[p] = fi.Size()
			}
			return nil
		})
		if err != nil {
			if len(left) != 0 {
				t.Fatalf("LocalPath failed (%v) and left %v", err, left)
			}
			return
		}
		if _, ok := left[path]; !ok || len(left) != 1 {
			t.Fatalf("LocalPath gave %q, on disk: %v", path, left)
		}
		// The oracle: the last answer, read by the standard library, says how
		// long the object is, and the file has exactly that.
		resp, rerr := http.ReadResponse(bufio.NewReader(bytes.NewReader(get)), &http.Request{Method: "GET"})
		if rerr == nil && resp.StatusCode >= 100 && resp.StatusCode < 200 {
			return // an interim answer first: the transport reads on
		}
		if rerr != nil {
			t.Fatalf("restored from an answer that can't be read: %v", rerr)
		}
		body, berr := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || berr != nil || (resp.ContentLength < 0 && len(resp.TransferEncoding) == 0) {
			t.Fatalf("restored from status %d, length %d, %v", resp.StatusCode, resp.ContentLength, berr)
		}
		if resp.Header.Get("Content-Encoding") != "" {
			return
		}
		if got, _ := os.ReadFile(path); !bytes.Equal(got, body) {
			t.Fatalf("restored %q, the object is %q", got, body)
		}
	})
}

// FuzzS3Put uploads through answers chosen by the fuzzer. Put says that the
// object is stored only when the endpoint said so, and what it sent is what
// it was given, in order.
func FuzzS3Put(f *testing.F) {
	const created = "<InitiateMultipartUploadResult><UploadId>u1</UploadId></InitiateMultipartUploadResult>"
	const stored = "<CompleteMultipartUploadResult><ETag>x</ETag></CompleteMultipartUploadResult>"
	f.Add([]byte("small"), created, `"e"`, stored, 0)
	f.Add([]byte("more than one part"), created, `"e"`, stored, 0)
	f.Add([]byte("exactly 16 bytes"), created, `"e"`, stored, 0)
	f.Add([]byte("more than one part"), created, `"e"`, "<Error><Code>InternalError</Code></Error>", 0)
	f.Add([]byte("more than one part"), "<html><UploadId>u</UploadId></html>", `"e"`, stored, 0)
	f.Add([]byte("more than one part"), created, "", stored, 0)
	f.Add([]byte("more than one part"), created, `</ETag><ETag>`, stored, 0)
	f.Add([]byte("more than one part"), created, `"e"`, stored, 503)
	f.Add([]byte("more than one part"), "<InitiateMultipartUploadResult><UploadId>u&amp;partNumber=1#/../</UploadId></InitiateMultipartUploadResult>", `"e"`, stored, 0)
	f.Fuzz(func(t *testing.T, data []byte, create, etag, complete string, status int) {
		if len(data) > 1<<10 || strings.ContainsAny(etag, "\r\n\x00") {
			return
		}
		var got bytes.Buffer
		var finished, aborted bool
		var upload string
		s := fuzzS3(t, roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/b/snap/sandboxes/x/mem" || r.URL.Host != "s3.test" {
				t.Fatalf("request to %s", r.URL)
			}
			var body []byte
			if r.Body != nil {
				body, _ = io.ReadAll(r.Body)
			}
			q := r.URL.Query()
			if id := q.Get("uploadId"); id != upload {
				t.Fatalf("upload id %q, want %q", id, upload)
			}
			if status != 0 && r.Method != http.MethodDelete {
				return answer(r, 100+int(uint(status)%500), complete), nil
			}
			switch {
			case r.Method == http.MethodDelete:
				aborted = true
				return answer(r, 204, ""), nil
			case r.Method == http.MethodPut:
				got.Write(body)
				resp := answer(r, 200, "")
				resp.Header.Set("ETag", etag)
				return resp, nil
			case q.Has("uploads"):
				var u struct {
					UploadID string `xml:"UploadId"`
				}
				xml.Unmarshal([]byte(create), &u)
				upload = u.UploadID
				return answer(r, 200, create), nil
			default:
				var sent struct {
					Part []struct{ ETag string }
				}
				if err := xml.Unmarshal(body, &sent); err != nil {
					t.Fatalf("the list of parts isn't XML: %v\n%s", err, body)
				}
				if want := (len(data) + 7) / 8; len(sent.Part) != want {
					t.Fatalf("%d parts, want %d:\n%s", len(sent.Part), want, body)
				}
				finished = true
				return answer(r, 200, complete), nil
			}
		}))
		n, err := s.Put(t.Context(), "sandboxes/x/mem", bytes.NewReader(data))
		if err != nil {
			if finished && !aborted {
				t.Fatalf("an upload that failed (%v) was left on the endpoint", err)
			}
			return
		}
		if status != 0 {
			if c := 100 + int(uint(status)%500); c < 200 || c > 299 {
				t.Fatalf("Put went through a %d", c)
			}
			return
		}
		if n != int64(len(data)) || !bytes.Equal(got.Bytes(), data) {
			t.Fatalf("Put(%q) = %d and sent %q", data, n, got.Bytes())
		}
		if len(data) > 8 && (!finished || rootName(complete) != "CompleteMultipartUploadResult" || rootName(create) != "InitiateMultipartUploadResult") {
			t.Fatalf("Put said that the object is stored after %q and %q", create, complete)
		}
	})
}
