package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
)

// codeOf is the code of an error that has none of its own.
func codeOf(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusConflict:
		return "conflict"
	case http.StatusGone:
		return "sandbox_lost"
	case http.StatusRequestEntityTooLarge:
		return "too_large"
	case http.StatusUnprocessableEntity:
		return "unprocessable"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusNotImplemented:
		return "not_supported"
	case http.StatusBadGateway:
		return "unreachable"
	case http.StatusServiceUnavailable:
		return "unavailable"
	case http.StatusGatewayTimeout:
		return "timeout"
	}
	if status >= 500 {
		return "internal"
	}
	return "error"
}

// repeatable reports whether sending r twice does the same as once. An exec is
// not, nor anything a program in the sandbox sees twice.
func repeatable(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete:
		return true
	case http.MethodPost:
		// What failed to start is cleaned up, see discardSandbox.
		p := r.URL.Path
		if p == "/v1/sandboxes" {
			return true
		}
		for _, op := range []string{"/pause", "/resume", "/wake", "/fork"} {
			if strings.HasSuffix(p, op) {
				return true
			}
		}
	}
	return false
}

// detail completes what is known of an error.
func detail(r *http.Request, status int, h http.Header, d proto.ErrorDetail) proto.ErrorDetail {
	if d.Code == "" {
		d.Code = codeOf(status)
	}
	switch status {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		// Nothing was done. A limit without a wait never has room for this.
		d.Retryable = d.Limit == nil || h.Get("Retry-After") != ""
	case http.StatusBadGateway, http.StatusGatewayTimeout:
		d.Retryable = repeatable(r)
	}
	if n, err := strconv.Atoi(h.Get("Retry-After")); err == nil && n > 0 {
		d.RetryAfterSec = n
	}
	return d
}

// errorBody is d in the form that r asks for.
func errorBody(r *http.Request, d proto.ErrorDetail) any {
	if strings.EqualFold(r.Header.Get(proto.HeaderErrors), proto.ErrorsStructured) {
		return struct {
			Error proto.ErrorDetail `json:"error"`
		}{d}
	}
	return apiErrorBody{d.Message, d.Code, d.Retryable, d.RetryAfterSec, d.Limit, d.URL, d.Region}
}

// apiErrorBody is an error as clients get it that don't ask for another form.
type apiErrorBody struct {
	Error         string            `json:"error"`
	Code          string            `json:"code"`
	Retryable     bool              `json:"retryable"`
	RetryAfterSec int               `json:"retry_after_sec,omitempty"`
	Limit         *proto.ErrorLimit `json:"limit,omitempty"`
	URL           string            `json:"url,omitempty"`
	Region        string            `json:"region,omitempty"`
}

// maxProxiedError bounds the error of a node or a guest that is rewritten. A
// longer one passes as it is.
const maxProxiedError = 64 << 10

// completeError gives an error of a node or a guest the fields that those of
// the gateway have.
func completeError(r *http.Request, resp *http.Response) error {
	if resp.StatusCode < 400 || resp.Header.Get("Content-Encoding") != "" {
		return nil
	}
	if t, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); t != "application/json" {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxProxiedError+1))
	rest := resp.Body
	pass := func(b []byte, more io.Reader) {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(b), more), rest}
	}
	if err != nil {
		pass(b, failedReader{err}) // cut short, for the client too
		return nil
	}
	d, ok := proto.ParseError(b)
	if len(b) > maxProxiedError || !ok {
		pass(b, rest)
		return nil
	}
	out, err := json.Marshal(errorBody(r, detail(r, resp.StatusCode, resp.Header, d)))
	if err != nil {
		return err
	}
	out = append(out, '\n')
	pass(out, http.NoBody)
	resp.ContentLength = int64(len(out))
	resp.TransferEncoding = nil
	resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
	return nil
}

type failedReader struct{ err error }

func (f failedReader) Read([]byte) (int, error) { return 0, f.err }
