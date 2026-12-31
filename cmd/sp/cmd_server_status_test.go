package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// What an upgrade has left: everything that isn't the newest version here, but
// for what ends by itself and what may not come back.
func TestWriteInstallation(t *testing.T) {
	at := time.Date(2026, 12, 31, 14, 2, 11, 0, time.Local)
	in := &app.Installation{
		Gateways: []app.GatewayStatus{
			{ID: "r1", Version: "0.2.0", Host: "gw1", Instance: "gateway-1", Since: at},
			{ID: "r2", Version: "0.1.4", Host: "gw1", Instance: "gateway-1", Since: at, Draining: true},
			{ID: "r3", Version: "0.2.0-rc1", Host: "gw2\x1b[31m", Instance: "gateway-1", Since: at,
				Old: []app.OlderStatus{{Version: "0.1.4", PID: 77, Open: map[string]int{"exec": 2}}}},
			{ID: "r4", Host: "", Since: at},
		},
		Nodes: []proto.AdminNode{
			{ID: "n1", Version: "0.2.0", State: "ready", Sandboxes: 4, LastHeartbeat: at},
			{ID: "n2", Version: "0.1.4", State: "ready", Cordoned: true, LastHeartbeat: at},
			{ID: "n3", Version: "0.1.4", State: "offline", LastHeartbeat: at},
			{ID: "n4", Version: "0.1.4", State: "revoked", LastHeartbeat: at},
		},
	}
	var b bytes.Buffer
	writeInstallation(&b, in)
	out := b.String()
	for _, want := range []string{
		"not known", "draining", "2 exec", "ready, cordoned",
		"left to upgrade to 0.2.0: 2 gateways (r3, r4), 2 nodes (n2, n3)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("a name reaches the terminal as it is:\n%q", out)
	}

	b.Reset()
	writeInstallation(&b, &app.Installation{Gateways: in.Gateways[:2], Nodes: in.Nodes[:1]})
	if !strings.Contains(b.String(), "everything runs 0.2.0; 1 gateway still drains") {
		t.Errorf("%s", b.String())
	}

	// After a way back it is the newer version that drains.
	b.Reset()
	writeInstallation(&b, &app.Installation{Gateways: []app.GatewayStatus{{ID: "r1", Version: "0.1.4"}, {ID: "r2", Version: "0.2.0", Draining: true}}})
	if !strings.Contains(b.String(), "everything runs 0.1.4; 1 gateway still drains") {
		t.Errorf("%s", b.String())
	}
}

func TestRunningDataDir(t *testing.T) {
	home, server, node := t.TempDir(), t.TempDir(), t.TempDir()
	replace(t, &unitDataDirs, []string{server, node})
	runs := func(dir string) {
		if err := os.MkdirAll(filepath.Join(dir, "handover"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "handover", "all.sock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := runningDataDir(home); got != home {
		t.Errorf("nothing runs: %s, want %s", got, home)
	}
	for _, want := range []string{node, server, home} {
		runs(want)
		if got := runningDataDir(home); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}

func TestServerStatusAll(t *testing.T) {
	s := startRealServer(t)
	out, err := s.sp("server", "status", "--all", "--data-dir", s.dir)
	if err != nil || !strings.Contains(out, "everything runs "+version) || !strings.Contains(out, "n1") {
		t.Fatalf("%v: %s", err, out)
	}
	out, err = s.sp("server", "status", "--all", "--json", "--data-dir", s.dir)
	var in app.Installation
	if err != nil || json.Unmarshal([]byte(out), &in) != nil || len(in.Gateways) != 1 || len(in.Nodes) != 1 {
		t.Fatalf("%v: %s", err, out)
	}
}
