package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestResizeGoesToTheNode(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	var got string
	now, next := proto.Size{VCPUs: 2, MemoryMiB: 2048, DiskMiB: 8192}, proto.Size{VCPUs: 4, MemoryMiB: 2048, DiskMiB: 8192}
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			b, _ := io.ReadAll(r.Body)
			got = r.URL.Path + " " + strings.TrimSpace(string(b))
		}
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: "sb1", State: proto.StateRunning, Size: &now, NextSize: &next})
	}))
	s.addSandbox("sb1", "a")
	const path = "/internal/v1/sandboxes/sb1 "
	for body, want := range map[string]struct {
		code int
		sent string
	}{
		`{"vcpus":4}`: {http.StatusOK, `{"vcpus":4}`},
		`{"memory_mib":4096,"disk_mib":9000,"restart":true}`: {http.StatusAccepted, `{"memory_mib":4096,"disk_mib":9000,"restart":true}`},
		`{"restart":true}`: {http.StatusAccepted, `{"restart":true}`},
	} {
		var sb proto.Sandbox
		if err := json.Unmarshal([]byte(s.want(want.code, "a", "PATCH", "/v1/sandboxes/sb1", body)), &sb); err != nil {
			t.Fatal(err)
		}
		if got != path+want.sent {
			t.Errorf("%s: the node got %s", body, got)
		}
		if sb.ID != "sb1" || sb.Size == nil || *sb.Size != now || sb.NextSize == nil || *sb.NextSize != next {
			t.Errorf("%s: the client got %+v", body, sb)
		}
	}
	var sb proto.Sandbox
	if err := json.Unmarshal([]byte(s.want(http.StatusOK, "a", "GET", "/v1/sandboxes/sb1", "")), &sb); err != nil {
		t.Fatal(err)
	}
	if sb.Size == nil || *sb.Size != now || sb.NextSize == nil {
		t.Errorf("a GET says %+v, %+v", sb.Size, sb.NextSize)
	}

	got = ""
	for body, says := range map[string]string{
		``:                            "nothing to change",
		`{}`:                          "nothing to change",
		`{"restart":false}`:           "nothing to change",
		`{"cpus":4}`:                  `unknown field \"cpus\"`,
		`{"vcpus":4,"env":{"A":"1"}}`: `unknown field \"env\"`,
		`{"vcpus":0}`:                 "vcpus must be from 1 to 32",
		`{"vcpus":33}`:                "vcpus must be",
		`{"memory_mib":127}`:          "memory_mib must be from 128",
		`{"memory_mib":-1}`:           "memory_mib must be",
		`{"disk_mib":1048577}`:        "disk_mib must be from 128 to 1048576",
		`{"disk_mib":"8G"}`:           `\"disk_mib\" must be an integer, not a string`,
		`{"disk_mib":99999999999999999999999999}`: `\"disk_mib\" is too large`,
	} {
		if text := s.want(http.StatusBadRequest, "a", "PATCH", "/v1/sandboxes/sb1", body); !strings.Contains(text, says) {
			t.Errorf("%s: %s, want %q", body, text, says)
		}
	}
	s.want(http.StatusNotFound, "a", "PATCH", "/v1/sandboxes/sb2", `{"vcpus":1}`)
	s.want(http.StatusNotFound, "b", "PATCH", "/v1/sandboxes/sb1", `{"vcpus":1}`)
	if got != "" {
		t.Errorf("the node was asked: %s", got)
	}
}

func TestResizeRefusedByTheNode(t *testing.T) {
	for name, tc := range map[string]struct {
		node http.Handler
		want int
		says string
	}{
		"an old one": {func() http.Handler {
			m := http.NewServeMux()
			m.HandleFunc("GET /internal/v1/sandboxes/{id}", func(http.ResponseWriter, *http.Request) {})
			return m
		}(), http.StatusConflict, "older than this server"},
		"another runtime": {http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "only the firecracker runtime can"})
		}), http.StatusConflict, "only the firecracker runtime can"},
		"too much": {http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the server of this sandbox has 2 CPUs"})
		}), http.StatusBadRequest, "has 2 CPUs"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t, store.NewMemory(), nil)
			s.addNode(tc.node)
			s.addSandbox("sb1", "a")
			if text := s.want(tc.want, "a", "PATCH", "/v1/sandboxes/sb1", `{"vcpus":4}`); !strings.Contains(text, tc.says) {
				t.Errorf("%s", text)
			}
		})
	}
}

func TestLogOfAJob(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(proto.HeaderLogOffset, "5")
		w.Header().Set(proto.HeaderLogEnd, "9")
		fmt.Fprint(w, r.URL.RequestURI())
	}))
	s.addSandbox("sb1", "a")
	rec := s.call(t.Context(), "a", "GET", "/v1/sandboxes/sb1/procs/42/log?offset=5", "")
	if rec.Code != 200 || rec.Body.String() != "/internal/v1/sandboxes/sb1/guest/v1/procs/42/log?offset=5" ||
		rec.Header().Get(proto.HeaderLogOffset) != "5" || rec.Header().Get(proto.HeaderLogEnd) != "9" {
		t.Fatalf("%d %s %v", rec.Code, rec.Body, rec.Header())
	}
	s.want(http.StatusNotFound, "b", "GET", "/v1/sandboxes/sb1/procs/42/log", "")
}
