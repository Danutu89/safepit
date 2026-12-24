package main

import (
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

// guestSamples is what "guest egress" prints.
type guestSamples struct {
	Micros   []int64 `json:"us"`
	Bytes    int64   `json:"bytes"`
	WallUs   int64   `json:"wall_us"`
	Errors   int     `json:"errors"`
	FirstErr string  `json:"first_error,omitempty"`
}

// cmdGuest runs inside a sandbox: a web server behind a preview, or a client
// behind the egress proxy. The base template has neither.
func cmdGuest(args []string) error {
	fs := flag.NewFlagSet("guest", flag.ExitOnError)
	listen := fs.String("listen", "", "serve HTTP here")
	target := fs.String("url", "", "request this through $HTTPS_PROXY")
	n := fs.Int("n", 1, "how many times, at most")
	budget := fs.Duration("budget", time.Second, "stop after this long")
	fresh := fs.Bool("fresh", false, "a new connection for every request")
	direct := fs.Bool("direct", false, "without the proxy")
	fs.Parse(args)
	if *listen != "" {
		body := []byte("ok\n")
		return http.ListenAndServe(*listen, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(body) }))
	}

	proxy, err := url.Parse(os.Getenv("HTTPS_PROXY"))
	if err != nil {
		return err
	}
	tr := &http.Transport{
		// Not ProxyFromEnvironment: it never uses a proxy for localhost.
		Proxy:             http.ProxyURL(proxy),
		DisableKeepAlives: *fresh,
		// The target and the interception CA are the benchmark's own.
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	if *direct {
		tr.Proxy = nil
	}
	hc := &http.Client{Transport: tr, Timeout: 2 * time.Minute}
	var s guestSamples
	begin := time.Now()
	for i := 0; i < *n && (i < 3 || time.Since(begin) < *budget); i++ {
		start := time.Now()
		got, err := fetch(hc, *target)
		if err != nil {
			s.Errors++
			s.FirstErr = err.Error()
			continue
		}
		s.Bytes += got
		s.Micros = append(s.Micros, time.Since(start).Microseconds())
	}
	s.WallUs = time.Since(begin).Microseconds()
	return json.NewEncoder(os.Stdout).Encode(s)
}

func fetch(hc *http.Client, u string) (int64, error) {
	resp, err := hc.Get(u)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	n, err := io.Copy(io.Discard, resp.Body)
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("status %s", resp.Status)
	}
	return n, err
}
