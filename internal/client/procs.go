package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/Danutu89/safepit/internal/proto"
)

// ListProcesses lists the background processes of a sandbox, also those that
// ended.
func (c *Client) ListProcesses(ctx context.Context, id string) ([]proto.Process, error) {
	var out []proto.Process
	err := c.doJSON(ctx, http.MethodGet, sandboxPath(id)+"/procs", nil, nil, &out)
	return out, err
}

// KillProcess kills a background process with all it started.
func (c *Client) KillProcess(ctx context.Context, id string, pid int) (proto.Process, error) {
	var p proto.Process
	err := c.doJSON(ctx, http.MethodPost, procPath(id, pid)+"/kill", nil, nil, &p)
	return p, err
}

func procPath(id string, pid int) string { return sandboxPath(id) + "/procs/" + strconv.Itoa(pid) }

// maxLogPart is more than what one answer has of a log.
const maxLogPart = 4 << 20

// ProcessLog reads what a background process wrote, from offset on. next is
// where to go on; the log ends there for now when more is false.
func (c *Client) ProcessLog(ctx context.Context, id string, pid int, offset int64) (part []byte, next int64, more bool, err error) {
	q := url.Values{"offset": {strconv.FormatInt(offset, 10)}}
	resp, err := c.send(ctx, http.MethodGet, procPath(id, pid)+"/log", q, nil, "", "")
	if err != nil {
		return nil, offset, false, err
	}
	defer resp.Body.Close()
	from, err1 := strconv.ParseInt(resp.Header.Get(proto.HeaderLogOffset), 10, 64)
	end, err2 := strconv.ParseInt(resp.Header.Get(proto.HeaderLogEnd), 10, 64)
	if err1 != nil || err2 != nil || from < 0 {
		return nil, offset, false, fmt.Errorf("unexpected answer to a request for a log: it doesn't say what part it is")
	}
	if part, err = io.ReadAll(io.LimitReader(resp.Body, maxLogPart)); err != nil {
		return nil, offset, false, c.hideKey(err)
	}
	next = from + int64(len(part))
	return part, next, next < end && len(part) > 0, nil
}
