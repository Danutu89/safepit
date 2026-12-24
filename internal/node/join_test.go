package node

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// TestJoinReRegisterSendsCurrentNodeToken: when heartbeats get 404 the node
// registers again and sends its current node token in X-Safepit-Node-Token; the
// first registration sends no such header.
func TestJoinReRegisterSendsCurrentNodeToken(t *testing.T) {
	var mu sync.Mutex
	registers := 0
	headers := []string{}
	auths := []string{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/v1/nodes/register", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		registers++
		n := registers
		headers = append(headers, r.Header.Get(proto.HeaderNodeToken))
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		nodeToken := "spn_first"
		if n >= 2 {
			nodeToken = "spn_second"
		}
		json.NewEncoder(w).Encode(proto.RegisterNodeResponse{NodeToken: nodeToken, HeartbeatIntervalS: 1})
	})
	mux.HandleFunc("POST /internal/v1/nodes/node1/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reg := registers
		mu.Unlock()
		if reg < 2 {
			w.WriteHeader(http.StatusNotFound) // force a re-register
			return
		}
		if r.Header.Get("Authorization") != "Bearer spn_second" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	rt, err := runtime.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := New(Config{ID: "node1", Runtime: rt, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer n.Close()
	if err := n.Join(ctx, JoinConfig{GatewayURL: srv.URL, JoinToken: "jointok", AdvertiseURL: srv.URL}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		got := registers >= 2
		mu.Unlock()
		if got {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("node did not re-register after heartbeat 404")
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(headers) < 2 || headers[0] != "" {
		t.Fatalf("first registration should not send X-Safepit-Node-Token: %q", headers)
	}
	if headers[1] != "spn_first" {
		t.Fatalf("re-register header X-Safepit-Node-Token = %q, want spn_first", headers[1])
	}
	if auths[0] != "Bearer jointok" || auths[1] != "Bearer jointok" {
		t.Fatalf("join token not sent: %q", auths)
	}
}

// TestWarnInsecureJoin: plain http to a non-loopback gateway logs a clear
// warning; https and loopback http do not.
func TestWarnInsecureJoin(t *testing.T) {
	for _, tc := range []struct {
		url  string
		warn bool
	}{
		{"http://10.0.0.5:8080", true},
		{"http://gateway.example.com", true},
		{"http://127.0.0.1:8080", false},
		{"http://localhost:8080", false},
		{"http://app.localhost:8080", false},
		{"http://[::1]:8080", false},
		{"https://gateway.example.com", false},
	} {
		var buf bytes.Buffer
		lg := slog.New(slog.NewTextHandler(&buf, nil))
		warnInsecureJoin(lg, tc.url)
		got := buf.Len() > 0
		if got != tc.warn {
			t.Fatalf("%s: warned=%v, want %v (%q)", tc.url, got, tc.warn, buf.String())
		}
	}
}
