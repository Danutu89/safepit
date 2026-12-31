package app

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func startReplica(t *testing.T, dir string, delay time.Duration) *App {
	t.Helper()
	a, err := Start(t.Context(), Config{
		Role: "gateway", HA: true, Domain: "safepit-test.local", DataDir: dir, DrainDelay: delay,
		Store: "sqlite:" + filepath.Join(dir, "safepit.db"), Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

// A client that has just connected when a replica stops still gets its answer:
// http.Server.Shutdown alone would close the connection.
func TestReplicaAnswersAConnectionFromJustBeforeTheStop(t *testing.T) {
	dir := socketDir(t)
	a := startReplica(t, dir, 0)
	conn, err := net.Dial("tcp", strings.TrimPrefix(a.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for deadline := time.Now().Add(10 * time.Second); !a.conns.expecting(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the connection was not accepted")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- a.Shutdown(ctx) }()
	for {
		c, err := net.Dial("tcp", strings.TrimPrefix(a.URL, "http://"))
		if err != nil {
			break // the port is closed
		}
		c.Close()
		if ctx.Err() != nil {
			t.Fatal("the port did not close")
		}
		time.Sleep(time.Millisecond)
	}
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, "GET /readyz HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || !resp.Close {
		t.Errorf("status %d, close %v; want 503 and a connection that ends", resp.StatusCode, resp.Close)
	}
	if err := <-stopped; err != nil {
		t.Error(err)
	}
}

// The delay is for a load balancer that has another replica to send clients to.
func TestDrainDelayNeedsAnotherReplica(t *testing.T) {
	dir := socketDir(t)
	const delay = 300 * time.Millisecond
	first, second := startReplica(t, dir, delay), startReplica(t, dir, time.Hour)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) { // each writes its row in the background
		if l, err := first.Store.(store.ReplicaStore).ListReplicas(t.Context(), time.Now().Add(-time.Minute)); err == nil && len(l) == 2 {
			break
		} else if time.Now().After(end) {
			t.Fatalf("the replicas don't know of each other: %v %v", l, err)
		}
	}
	stop := func(a *App) time.Duration {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		began := time.Now()
		if err := a.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		return time.Since(began)
	}
	if took := stop(first); took < delay {
		t.Errorf("with another replica it stopped after %v, before --drain-delay", took)
	}
	stop(second) // would take an hour
}
