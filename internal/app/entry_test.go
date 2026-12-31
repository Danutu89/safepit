package app

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/entrycheck"
)

// A node opens and closes with what the last test wrote, without a restart.
func TestNodeEntry(t *testing.T) {
	var log bytes.Buffer
	cfg := &Config{DataDir: t.TempDir(), EntryCheck: entrycheck.Full, Logger: slog.New(slog.NewTextHandler(&log, nil))}
	entry, err := nodeEntry(cfg, "firecracker")
	if err != nil {
		t.Fatal(err)
	}
	res := entrycheck.Result{Level: entrycheck.Full, Passed: true, At: time.Now(), Machine: entrycheck.Machine(), Runtime: "firecracker", CPU: "T2", PortMbps: 940}
	save := func(change func(*entrycheck.Result)) {
		t.Helper()
		r := res
		change(&r)
		if err := entrycheck.Save(cfg.DataDir, r); err != nil {
			t.Fatal(err)
		}
	}
	if e := entry("T2"); !e.Closed || e.PortMbps != 0 {
		t.Errorf("before any test: %+v", e)
	}
	save(func(*entrycheck.Result) {})
	for range 3 {
		if e := entry("T2"); e.Closed || e.PortMbps != 940 {
			t.Errorf("after it passed: %+v", e)
		}
	}
	if e := entry("T2A"); !e.Closed {
		t.Error("open on another CPU")
	}
	save(func(r *entrycheck.Result) { r.Passed = false })
	if e := entry("T2"); !e.Closed || e.PortMbps != 940 {
		t.Errorf("after one failed: %+v", e)
	}
	save(func(r *entrycheck.Result) { r.Machine = "other" })
	if e := entry("T2"); !e.Closed || e.PortMbps != 0 {
		t.Errorf("on a copy of the disk: %+v", e)
	}
	if n := strings.Count(log.String(), "the node is open"); n != 1 {
		t.Errorf("it said %d times that it is open:\n%s", n, &log)
	}

	// A node that needs no test is open whatever is there.
	cfg.EntryCheck = ""
	if entry, err = nodeEntry(cfg, "local"); err != nil || entry("").Closed {
		t.Errorf("without a test: %v", err)
	}
	for level, runtime := range map[string]string{"half": "firecracker", entrycheck.Short: "local"} {
		cfg.EntryCheck = level
		if _, err := nodeEntry(cfg, runtime); err == nil {
			t.Errorf("%s with %s was taken", level, runtime)
		}
	}
}
