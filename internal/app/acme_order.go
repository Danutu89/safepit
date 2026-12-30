package app

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"sync"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

func newACMEClient(directory string) *acme.Client {
	if directory == "" {
		directory = autocert.DefaultACMEDirectory
	}
	return &acme.Client{DirectoryURL: directory, HTTPClient: &http.Client{Transport: &orderLocation{}}}
}

// orderLocation adds the address of an order to the answer that lacks it. An
// authority that signs in the background answers "processing" to the request that
// finalizes an order, and acme then asks for the order at the Location of that
// answer. RFC 8555 doesn't promise one there, only when the order is made. acme
// v0.58 remembers it by itself, but needs Go 1.26.
type orderLocation struct {
	mu     sync.Mutex
	orders map[string]string // the address of an order by the one that finalizes it
}

// maxOrder is more than an answer about an order has.
const maxOrder = 1 << 20

func (l *orderLocation) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil || req.Method != http.MethodPost || res.StatusCode/100 != 2 {
		return res, err
	}
	if t, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); t != "application/json" {
		return res, nil
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxOrder))
	rest := io.Reader(res.Body)
	if err != nil {
		rest = failedReader{err}
	}
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(b), rest), res.Body}
	var order struct {
		Finalize string `json:"finalize"`
	}
	if json.Unmarshal(b, &order) != nil || order.Finalize == "" {
		return res, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if at := res.Header.Get("Location"); at != "" {
		if l.orders == nil || len(l.orders) >= 1000 { // of orders that were never finalized
			l.orders = map[string]string{}
		}
		l.orders[order.Finalize] = at
	} else if at := l.orders[req.URL.String()]; at != "" {
		res.Header.Set("Location", at)
	}
	return res, nil
}

type failedReader struct{ err error }

func (r failedReader) Read([]byte) (int, error) { return 0, r.err }
