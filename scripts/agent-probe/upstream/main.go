// Command upstream plays the LLM providers for probe.sh: it answers every host
// over TLS with a certificate of a throwaway CA, logs the credentials it was
// sent (from the host or the placeholder) and streams a one-word answer in the provider's format.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	hosts := flag.String("hosts", "", "comma-separated names of the certificate")
	caOut := flag.String("ca-out", "", "file the CA certificate is written to")
	flag.Parse()

	cert, ca := issue(strings.Split(*hosts, ","))
	if err := os.WriteFile(*caOut, ca, 0o644); err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: ":443", Handler: http.HandlerFunc(serve), TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
	log.Fatal(srv.ListenAndServeTLS("", ""))
}

func serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	seen := map[string]string{}
	for _, h := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Upgrade", "Accept-Encoding"} {
		if v := r.Header.Get(h); v != "" {
			seen[h] = kind(v)
		}
	}
	b, _ := json.Marshal(map[string]any{"host": r.Host, "method": r.Method, "path": r.URL.RequestURI(), "headers": seen, "bytes": len(body)})
	fmt.Println(string(b))

	p := r.URL.Path
	switch {
	case strings.HasSuffix(p, "/messages"):
		sse(w, true,
			`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-probe","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"PROBE-OK"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`)
	case strings.HasSuffix(p, "/responses"):
		item := `{"type":"message","id":"m1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"PROBE-OK","annotations":[]}]}`
		sse(w, true,
			`{"type":"response.created","sequence_number":0,"response":{"id":"r1","object":"response","created_at":1,"status":"in_progress","model":"gpt-probe","output":[]}}`,
			`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"m1","role":"assistant","status":"in_progress","content":[]}}`,
			`{"type":"response.output_text.delta","sequence_number":2,"item_id":"m1","output_index":0,"content_index":0,"delta":"PROBE-OK"}`,
			`{"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":`+item+`}`,
			`{"type":"response.completed","sequence_number":4,"response":{"id":"r1","object":"response","created_at":1,"status":"completed","model":"gpt-probe","output":[`+item+`],"usage":{"input_tokens":1,"input_tokens_details":{"cached_tokens":0},"output_tokens":1,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":2}}}`)
	case strings.HasSuffix(p, "/hello"): // Claude Code's connection check
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"message":"hello"}`)
	case strings.HasSuffix(p, "/chat/completions"):
		sse(w, false,
			`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"probe","choices":[{"index":0,"delta":{"role":"assistant","content":"PROBE-OK"},"finish_reason":null}]}`,
			`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"probe","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
			`[DONE]`)
	case strings.Contains(p, ":streamGenerateContent"):
		sse(w, false, `{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"PROBE-OK"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":{"type":"not_found_error","message":"probe: no such path"}}`)
	}
}

// kind says which key v holds; anything else is shown as it is.
func kind(v string) string {
	switch {
	case strings.Contains(v, "REAL-"):
		return "from-host"
	case strings.Contains(v, "sp-proxy-managed"):
		return "placeholder"
	}
	return v
}

func sse(w http.ResponseWriter, named bool, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range events {
		if named {
			var t struct{ Type string }
			json.Unmarshal([]byte(e), &t)
			fmt.Fprintf(w, "event: %s\n", t.Type)
		}
		fmt.Fprintf(w, "data: %s\n\n", e)
		w.(http.Flusher).Flush()
	}
}

func issue(hosts []string) (tls.Certificate, []byte) {
	must := func(err error) {
		if err != nil {
			log.Fatal(err)
		}
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(err)
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "probe CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	must(err)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(err)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "probe"}, DNSNames: hosts, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	must(err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
}
