package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestResizeCommand(t *testing.T) {
	setupTestHome(t)
	old := rebuildPoll
	rebuildPoll = time.Millisecond
	t.Cleanup(func() { rebuildPoll = old })
	now, next := proto.Size{VCPUs: 2, MemoryMiB: 2048, DiskMiB: 20480}, proto.Size{VCPUs: 4, MemoryMiB: 2048, DiskMiB: 20480}
	var got string
	steps := []*proto.Rebuild{}
	var back *proto.SizeRevert
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sb := proto.Sandbox{ID: "sb1", State: proto.StateRunning, Size: &now, NextSize: &next}
		if back != nil {
			sb.Size, sb.NextSize, sb.SizeRevert = &next, nil, back
		}
		if r.Method == http.MethodPatch {
			b, _ := io.ReadAll(r.Body)
			got = r.URL.Path + " " + strings.TrimSpace(string(b))
		}
		if len(steps) > 0 {
			if sb.Rebuild = steps[0]; len(steps) > 1 {
				steps = steps[1:]
			} else {
				sb.Size, sb.NextSize = &next, nil
			}
		}
		_ = json.NewEncoder(w).Encode(sb)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")

	out, errOut := captureCLI(t, nil)
	if err := cmdResize([]string{"sb1", "--vcpus", "4", "--disk", "20G"}); err != nil {
		t.Fatal(err)
	}
	if want := `/v1/sandboxes/sb1 {"vcpus":4,"disk_mib":20480}`; got != want {
		t.Errorf("the server got %s, want %s", got, want)
	}
	if want := "sb1 has 2 vCPUs, 2048 MiB of memory, 20480 MiB of disk\n" +
		"After a restart: 4 vCPUs, 2048 MiB of memory, 20480 MiB of disk. To restart it now: sp resize sb1 --restart\n"; errOut.String() != want || out.String() != "" {
		t.Errorf("printed %q and %q, want %q", out, errOut, want)
	}

	back = &proto.SizeRevert{VCPUs: 2, MemoryMiB: 2048, At: time.Now().Add(time.Hour)}
	_, errOut = captureCLI(t, nil)
	if err := cmdResize([]string{"--vcpus", "4", "--revert-after", "1h", "sb1"}); err != nil {
		t.Fatal(err)
	}
	if want := `/v1/sandboxes/sb1 {"vcpus":4,"revert_after_sec":3600}`; got != want {
		t.Errorf("the server got %s, want %s", got, want)
	}
	if want := "It gets back 2 vCPUs and 2048 MiB of memory after " + back.At.Local().Format("15:04") + ", once it needs no more\n"; !strings.HasSuffix(errOut.String(), want) {
		t.Errorf("printed %q, want %q at the end", errOut, want)
	}
	for waits, want := range map[string]string{"": "once it needed no more for a minute", proto.RevertWaitsCPU: "once it has less for its CPUs to do", proto.RevertWaitsMemory: "once its memory fits",
		proto.RevertWaitsCommand: "once the command that runs is done", "later": "once it needed no more for a minute"} {
		r := proto.SizeRevert{VCPUs: 2, MemoryMiB: 2048, At: time.Now(), WaitsFor: waits}
		if got := revertText(r, r.At.Add(time.Second)); got != "2 vCPUs and 2048 MiB of memory "+want {
			t.Errorf("%q: %s", waits, got)
		}
	}
	back = nil

	resizing := func(step string) *proto.Rebuild {
		return &proto.Rebuild{Kind: proto.RebuildResize, State: proto.RebuildRunning, Step: step}
	}
	steps = []*proto.Rebuild{resizing("stopping the programs"), resizing("starting on the same disk"), {Kind: proto.RebuildResize, State: proto.RebuildDone}}
	_, errOut = captureCLI(t, nil)
	if err := cmdResize([]string{"--memory", "8G", "--restart", "sb1"}); err != nil {
		t.Fatal(err)
	}
	if want := `/v1/sandboxes/sb1 {"memory_mib":8192,"restart":true}`; got != want {
		t.Errorf("the server got %s, want %s", got, want)
	}
	if want := "stopping the programs...\nstarting on the same disk...\nsb1 has 4 vCPUs, 2048 MiB of memory, 20480 MiB of disk\n"; errOut.String() != want {
		t.Errorf("printed %q, want %q", errOut, want)
	}

	steps = []*proto.Rebuild{{Kind: proto.RebuildResize, State: proto.RebuildFailed, Step: "starting on the same disk", Error: "no room\x1b[2J"}}
	err := cmdResize([]string{"--restart", "sb1"})
	if err == nil || !strings.Contains(err.Error(), "failed while starting on the same disk: no room") || !strings.Contains(err.Error(), "all of its files") || strings.Contains(err.Error(), "\x1b") {
		t.Errorf("a restart that fails: %v", err)
	}

	got = ""
	for _, args := range [][]string{{"sb1"}, {"--vcpus", "2"}, {"--vcpus", "0", "sb1"}, {"--vcpus", "two", "sb1"}, {"--memory", "8T8", "sb1"}, {"--disk", "-1", "sb1"}, {"--vcpus", "4", "--revert-after", "30s", "sb1"}, {"--vcpus", "4", "--revert-after", "25h", "sb1"}, {"--vcpus", "4", "--revert-after", "15", "sb1"}, {"--vcpus", "4", "--revert-after", "15m", "--restart", "sb1"}, {"--vcpus", "2", "sb1", "sb2"}} {
		if err := cmdResize(args); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	if got != "" {
		t.Errorf("the server was asked: %s", got)
	}
}

// Processes of the host have no size of their own.
func TestResizeOnTheLocalRuntime(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	id := createCLI(t)
	_, _, err := runCLI(t, "", func() error { return cmdResize([]string{"--vcpus", "1", id}) })
	if err == nil || !strings.Contains(err.Error(), "only the firecracker runtime") {
		t.Fatalf("got %v", err)
	}
}
