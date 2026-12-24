package node

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/runtime"
)

func TestNodeTokenPersistBeforeUseAndTransitionAuth(t *testing.T) {
	var mu sync.Mutex
	registers := 0
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/v1/nodes/register", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		registers++
		mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"node_token": "spn_t1", "heartbeat_interval_s": 1})
	})
	mux.HandleFunc("POST /internal/v1/nodes/n1/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer spn_t1":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"node_token": "spn_t2"})
		case "Bearer spn_t2":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	rt, err := runtime.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "node-token")
	n := New(Config{
		ID: "n1", Runtime: rt, TokenPath: tokenPath, TokenGrace: 40 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	defer n.Close()
	ctx := context.Background()
	jc := JoinConfig{GatewayURL: srv.URL, JoinToken: "jointok"}
	if _, err := n.Register(ctx, jc); err != nil {
		t.Fatal(err)
	}
	if n.currentToken() != "spn_t1" {
		t.Fatalf("current token = %q", n.currentToken())
	}

	// A persist failure must not switch to the new token before it is on disk:
	// make the token path unwritable (parent is a regular file).
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	n.cfg.TokenPath = filepath.Join(blocker, "node-token")
	if _, err := n.heartbeatOnce(ctx, jc); err == nil {
		t.Fatal("heartbeat accepted a new token that could not be persisted")
	}
	if n.currentToken() != "spn_t1" {
		t.Fatalf("switched to unpersisted token %q", n.currentToken())
	}

	// Once persistence works again the next heartbeat persists before using.
	n.cfg.TokenPath = tokenPath
	if _, err := n.heartbeatOnce(ctx, jc); err != nil {
		t.Fatalf("heartbeat after fixing token path: %v", err)
	}
	if n.currentToken() != "spn_t2" {
		t.Fatalf("current token = %q, want spn_t2", n.currentToken())
	}
	b, _ := os.ReadFile(tokenPath)
	var f nodeTokenFile
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if f.Token != "spn_t2" || f.Previous != "spn_t1" {
		t.Fatalf("token file = %+v", f)
	}

	// During the transition gateway->node calls accept both tokens.
	if !n.acceptNodeToken("spn_t1") || !n.acceptNodeToken("spn_t2") {
		t.Fatal("transition should accept both old and new tokens")
	}
	if n.acceptNodeToken("spn_wrong") {
		t.Fatal("accepted a wrong token")
	}
	// After the grace window the previous token is rejected.
	time.Sleep(60 * time.Millisecond)
	if n.acceptNodeToken("spn_t1") {
		t.Fatal("previous token accepted after grace")
	}
	if !n.acceptNodeToken("spn_t2") {
		t.Fatal("current token rejected after grace")
	}
}

func TestNodeTokenPreviousFallbackOnRejectedCurrent(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/v1/nodes/register", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"node_token": "spn_t1", "heartbeat_interval_s": 1})
	})
	mux.HandleFunc("POST /internal/v1/nodes/n1/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer spn_t1":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	rt, err := runtime.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a persisted token that the gateway does not know (current) with
	// the valid one as previous: after the rejected heartbeat the node falls
	// back to the previous token.
	n := New(Config{ID: "n1", Runtime: rt, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	defer n.Close()
	n.installTokens("spn_new_lost", "spn_t1")
	ctx := context.Background()
	if _, err := n.heartbeatOnce(ctx, JoinConfig{GatewayURL: srv.URL, JoinToken: "jointok"}); err != nil {
		t.Fatalf("fallback heartbeat: %v", err)
	}
	if n.currentToken() != "spn_t1" {
		t.Fatalf("current token after fallback = %q, want spn_t1", n.currentToken())
	}
}
