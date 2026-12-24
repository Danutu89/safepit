package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Flags after the first id are not parsed by package flag. `sp rm ID --url X`
// used to delete ID on the default gateway and then try "--url" as an id.
func TestRmRefusesFlagsAfterIDs(t *testing.T) {
	setupTestHome(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	captureCLI(t, nil)
	err := cmdRm([]string{"abc", "--url", "http://other.example"})
	if err == nil || !strings.Contains(err.Error(), "before") || hits.Load() != 0 {
		t.Fatalf("err=%v after %d requests", err, hits.Load())
	}
	if err := cmdRm([]string{"--url", srv.URL, "abc"}); err != nil || hits.Load() != 1 {
		t.Fatalf("flags first: %v, %d requests", err, hits.Load())
	}
}
