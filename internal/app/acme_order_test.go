package app

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
)

// An authority that signs in the background answers the last request of an order
// with "processing". RFC 8555 doesn't ask it to say again where the order is, and
// Pebble doesn't.
func TestCertificateOfAnOrderInProcess(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "x"}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, crypto.Signer(key))
	if err != nil {
		t.Fatal(err)
	}
	for name, location := range map[string]bool{"without its address": false, "with it": true} {
		t.Run(name, func(t *testing.T) {
			var ts *httptest.Server
			polled := 0
			ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Replay-Nonce", "n")
				w.Header().Set("Content-Type", "application/json")
				order := func(status string) string {
					return fmt.Sprintf(`{"status":%q,"finalize":"%s/finalize/1","certificate":"%s/cert/1"}`, status, ts.URL, ts.URL)
				}
				switch r.URL.Path {
				case "/dir":
					fmt.Fprintf(w, `{"newNonce":"%[1]s/nonce","newAccount":"%[1]s/account","newOrder":"%[1]s/new"}`, ts.URL)
				case "/nonce":
				case "/new":
					w.Header().Set("Location", ts.URL+"/order/1")
					w.WriteHeader(http.StatusCreated)
					io.WriteString(w, order("ready"))
				case "/finalize/1":
					if location {
						w.Header().Set("Location", ts.URL+"/order/1")
					}
					io.WriteString(w, order("processing"))
				case "/order/1":
					polled++
					io.WriteString(w, order("valid"))
				case "/cert/1":
					w.Header().Set("Content-Type", "application/pem-certificate-chain")
					pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: der})
				default:
					t.Errorf("asked for %s", r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer ts.Close()
			c := newACMEClient(ts.URL + "/dir")
			c.Key, c.KID = key, acme.KeyID(ts.URL+"/account/1")
			o, err := c.AuthorizeOrder(t.Context(), acme.DomainIDs("x"))
			if err != nil {
				t.Fatal(err)
			}
			got, _, err := c.CreateOrderCert(t.Context(), o.FinalizeURL, []byte("csr"), true)
			if err != nil || len(got) != 1 || polled != 1 {
				t.Errorf("%d certificates, the order was asked for %d times, %v", len(got), polled, err)
			}
		})
	}
}

// What isn't the answer to an order goes through as it is.
func TestOrderLocationLeavesTheRest(t *testing.T) {
	big := strings.Repeat("x", 3<<20)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json" {
			w.Header().Set("Content-Type", "application/json")
		}
		io.WriteString(w, big)
	}))
	defer ts.Close()
	hc := newACMEClient(ts.URL).HTTPClient
	for _, path := range []string{"/json", "/other"} {
		res, err := hc.Post(ts.URL+path, "application/jose+json", nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(res.Body)
		res.Body.Close()
		if string(b) != big || err != nil || res.Header.Get("Location") != "" {
			t.Errorf("%s: %d bytes, %v, %q", path, len(b), err, res.Header)
		}
	}
}
