package e2e

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

func writeTestCert(t *testing.T, dir string) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	certFile = filepath.Join(dir, "tls.crt")
	keyFile = filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	return certFile, keyFile, pool
}

// TestTLSFilesTunnelWebSocketAndSSE starts a gateway with --tls=files (a
// self-signed certificate) and a node joining over HTTPS in tunnel mode, then
// exercises create, SSE exec and a WebSocket preview through TLS + tunnel.
func TestTLSFilesTunnelWebSocketAndSSE(t *testing.T) {
	dir, err := os.MkdirTemp("", "sptls")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	certFile, keyFile, pool := writeTestCert(t, dir)
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gw, err := app.Start(ctx, app.Config{
		Role: "gateway", Listen: "127.0.0.1:0", DataDir: dir, Store: "memory",
		Domain: "safepit-test.local", TLS: app.TLSModeFiles, TLSCert: certFile, TLSKey: keyFile,
		Logger: lg,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	if !strings.HasPrefix(gw.URL, "https://127.0.0.1:") {
		t.Fatalf("gateway URL = %q, want https://127.0.0.1:<port>", gw.URL)
	}
	key, err := gw.Gateway.CreateAPIKey(ctx, "o1", "tls")
	if err != nil {
		t.Fatal(err)
	}

	rt, err := runtime.NewLocal(filepath.Join(dir, "rt"))
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(filepath.Join(dir, "snap"))
	if err != nil {
		t.Fatal(err)
	}
	n := node.New(node.Config{ID: "node-tls", Runtime: rt, Snapshots: snaps, Logger: lg})
	defer n.Close()
	jc := node.JoinConfig{
		GatewayURL: gw.URL, JoinToken: gw.JoinToken,
		TLSConfig: &tls.Config{RootCAs: pool},
	}
	if err := n.Join(ctx, jc); err != nil {
		t.Fatalf("node join over TLS: %v", err)
	}

	// TLS 1.1 must be refused (TLS 1.2 minimum).
	u, _ := url.Parse(gw.URL)
	badConn, err := tls.Dial("tcp", u.Host, &tls.Config{RootCAs: pool, MaxVersion: tls.VersionTLS11})
	if err == nil {
		badConn.Close()
		t.Fatal("TLS 1.1 handshake succeeded; want TLS 1.2 minimum")
	}

	hc := &http.Client{Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{RootCAs: pool}}, Timeout: 30 * time.Second}
	c := &api{t: t, base: gw.URL, key: key, hc: hc}

	var sb proto.Sandbox
	if code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}); code != http.StatusCreated {
		t.Fatalf("create over TLS: %d %s", code, body)
	} else if err := json.Unmarshal(body, &sb); err != nil {
		t.Fatal(err)
	}
	g := c.sandbox(sb.ID)

	// SSE over TLS websocket? SSE exec via gateway -> tunnel (inside TLS) -> guest.
	var streamed strings.Builder
	exit, err := g.ExecStream(ctx, proto.ExecRequest{Shell: "for i in 1 2 3; do echo $i; done"}, func(ev proto.ExecEvent) {
		if ev.Type == "stdout" {
			streamed.WriteString(ev.Data)
		}
	})
	if err != nil || exit != 0 || streamed.String() != "1\n2\n3\n" {
		t.Fatalf("SSE over TLS: exit=%d err=%v out=%q", exit, err, streamed.String())
	}

	// WebSocket preview over TLS through the tunnel.
	port, _ := startWSEcho(t)
	host := fmt.Sprintf("%d-%s.safepit.safepit-test.local", port, sb.ID)
	wsRoundTripTLS(t, c.base, host, pool)
	ptyRoundTrip(t, c, sb.ID)
}

func wsRoundTripTLS(t *testing.T, base, previewHost string, pool *x509.CertPool) {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", u.Host, &tls.Config{RootCAs: pool})
	if err != nil {
		t.Fatalf("tls dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	keyBytes := make([]byte, 16)
	rand.Read(keyBytes)
	key := base64.StdEncoding.EncodeToString(keyBytes)
	fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", previewHost, key)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		t.Fatalf("tls websocket response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		t.Fatalf("tls websocket handshake: %d %s", resp.StatusCode, b)
	}
	if resp.ProtoMajor != 1 {
		t.Fatalf("websocket negotiated %s, want HTTP/1.1", resp.Proto)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") {
		t.Fatalf("upgrade header = %q", resp.Header.Get("Upgrade"))
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if got, want := resp.Header.Get("Sec-WebSocket-Accept"), base64.StdEncoding.EncodeToString(sum[:]); got != want {
		t.Fatalf("Sec-WebSocket-Accept = %q, want %q", got, want)
	}
	payload := []byte("hello")
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	frame := []byte{0x81, 0x80 | byte(len(payload))}
	frame = append(frame, mask[:]...)
	for i, c := range payload {
		frame = append(frame, c^mask[i%4])
	}
	if _, err := conn.Write(frame); err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 2)
	if _, err := io.ReadFull(br, head); err != nil {
		t.Fatalf("read echo header: %v", err)
	}
	if head[0] != 0x81 || head[1] != byte(len(payload)) {
		t.Fatalf("echo frame header = %x", head)
	}
	echoed := make([]byte, len(payload))
	if _, err := io.ReadFull(br, echoed); err != nil {
		t.Fatalf("read echo payload: %v", err)
	}
	if string(echoed) != "hello" {
		t.Fatalf("echoed payload = %q", echoed)
	}
}
