package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// rebuildServer answers the calls about sb1: the one that starts a rebuild with
// the first of rebuilds, and each GET after it with the next. nil is a node that
// doesn't know of one.
func rebuildServer(t *testing.T, rebuilds ...*proto.Rebuild) *[]string {
	t.Helper()
	setupTestHome(t)
	old := rebuildPoll
	rebuildPoll = time.Millisecond
	t.Cleanup(func() { rebuildPoll = old })
	var kept []string
	started := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sb := proto.Sandbox{ID: "sb1", Template: "navi", State: proto.StateRunning}
		if r.Method == http.MethodPost {
			var req proto.RebuildRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.URL.Path != "/v1/sandboxes/sb1/rebuild" {
				t.Errorf("%s: %v", r.URL.Path, err)
			}
			kept, started = append([]string{"started"}, req.Keep...), true
		}
		if started {
			sb.Rebuild = rebuilds[0]
			if len(rebuilds) > 1 {
				rebuilds = rebuilds[1:]
			}
		}
		_ = json.NewEncoder(w).Encode(sb)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	return &kept
}

func TestRebuildShowsItsSteps(t *testing.T) {
	running := func(step string) *proto.Rebuild { return &proto.Rebuild{State: proto.RebuildRunning, Step: step} }
	kept := rebuildServer(t, running("starting the new image"), running("copying the files"), running("copying the files"),
		nil, running("copying the files"), &proto.Rebuild{State: proto.RebuildDone, CopiedBytes: 5 << 20})
	_, errOut := captureCLI(t, nil)
	if err := cmdRebuild([]string{"-y", "--keep", "/opt/a", "--keep", "/opt/b", "sb1"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"started", "/opt/a", "/opt/b"}; !slices.Equal(*kept, want) {
		t.Errorf("the server got %v, want %v", *kept, want)
	}
	if want := "starting the new image...\ncopying the files...\nsb1 is rebuilt, with 5 MiB of its files\n"; errOut.String() != want {
		t.Errorf("said %q, want %q", errOut, want)
	}
}

func TestRebuildThatFails(t *testing.T) {
	for name, tc := range map[string]struct {
		last *proto.Rebuild
		want string
	}{
		"failed":              {&proto.Rebuild{State: proto.RebuildFailed, Step: "copying the files", Error: "disk full"}, "while copying the files: disk full"},
		"nobody knows of one": {nil, "no longer knows"},
	} {
		t.Run(name, func(t *testing.T) {
			rebuildServer(t, tc.last)
			captureCLI(t, nil)
			if err := cmdRebuild([]string{"-y", "sb1"}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRebuildAsksFirst(t *testing.T) {
	for answer, goes := range map[string]bool{"y\n": true, "YES\n": true, "n\n": false, "\n": false, "": false} {
		kept := rebuildServer(t, &proto.Rebuild{State: proto.RebuildDone})
		_, errOut := captureCLI(t, strings.NewReader(answer))
		err := cmdRebuild([]string{"--keep", "/opt/a", "sb1"})
		if (err == nil) != goes || (len(*kept) > 0) != goes {
			t.Errorf("answer %q: %v, the server got %v", answer, err, *kept)
		}
		for _, want := range []string{"sb1", "navi", "/workspace", "/opt/a"} {
			if !strings.Contains(errOut.String(), want) {
				t.Errorf("the question has no %q: %s", want, errOut)
			}
		}
	}
}
