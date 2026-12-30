package guest

import (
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

// Calls whose answer may be much more than the caller wants, read as far as it
// wants it.

// open sends a GET and returns its answer, whose body the caller closes.
func (c *Client) open(ctx context.Context, path string, q url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(path, q), nil)
	if err != nil {
		return nil, err
	}
	for k, vs := range c.Header {
		req.Header[http.CanonicalHeaderKey(k)] = vs
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, decodeErr(resp)
	}
	return resp, nil
}

// with is c with one more header.
func (c *Client) with(header, value string) *Client {
	cc := *c
	if cc.Header = c.Header.Clone(); cc.Header == nil {
		cc.Header = http.Header{}
	}
	cc.Header.Set(header, value)
	return &cc
}

// ExecEnds is Exec for who needs no more of an output than about head bytes of
// its beginning and tail bytes of its end. It gets more of a command that is
// still running, and all that an older guest has.
func (c *Client) ExecEnds(ctx context.Context, req proto.ExecRequest, head, tail int) (proto.ExecResult, error) {
	return c.with(proto.HeaderKeepOutput, fmt.Sprintf("%d,%d", head, tail)).Exec(ctx, req)
}

// OpenFile is ReadFile in pieces. size is -1 for a file that doesn't know its
// own. A read that fails gives a CutAnswerError.
func (c *Client) OpenFile(ctx context.Context, path string) (f io.ReadCloser, size int64, err error) {
	resp, err := c.open(ctx, "/v1/files", url.Values{"path": {path}})
	if err != nil {
		return nil, 0, err
	}
	return cutReader{resp.Body}, resp.ContentLength, nil
}

type cutReader struct{ io.ReadCloser }

func (r cutReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		err = &CutAnswerError{err}
	}
	return n, err
}

// ListFirst is ListFiles that keeps the first keep entries. all counts them all.
func (c *Client) ListFirst(ctx context.Context, path string, keep int) (list []proto.FileEntry, all int, err error) {
	resp, err := c.open(ctx, "/v1/files/list", url.Values{"path": {path}})
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	d := json.NewDecoder(resp.Body)
	if t, err := d.Token(); err != nil || t != json.Delim('[') {
		return nil, 0, cutAnswer(errors.Join(errors.New("the list of files is not a list"), err))
	}
	for ; d.More(); all++ {
		var e proto.FileEntry
		if err := d.Decode(&e); err != nil {
			return nil, 0, cutAnswer(err)
		}
		if all < keep {
			list = append(list, e)
		}
	}
	_, err = d.Token()
	return list, all, cutAnswer(err)
}

// ProcLog reads at most limit bytes of the output of a background process, from
// offset on. from is where they begin: later than offset when what was there is
// gone. end is how much the process has written so far.
func (c *Client) ProcLog(ctx context.Context, pid int, offset int64, limit int) (part []byte, from, end int64, err error) {
	// An older guest sends more than limit, which is cut off below.
	resp, err := c.with(proto.HeaderLogLimit, strconv.Itoa(limit)).open(ctx, fmt.Sprintf("/v1/procs/%d/log", pid), url.Values{"offset": {strconv.FormatInt(offset, 10)}})
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()
	from, err1 := strconv.ParseInt(resp.Header.Get(proto.HeaderLogOffset), 10, 64)
	end, err2 := strconv.ParseInt(resp.Header.Get(proto.HeaderLogEnd), 10, 64)
	if err1 != nil || err2 != nil {
		return nil, 0, 0, errors.New("the answer to a request for a log doesn't say which part it is")
	}
	part, err = io.ReadAll(io.LimitReader(resp.Body, int64(limit)))
	return part, from, end, cutAnswer(err)
}
