package e2e

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/oci/ocitest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// want is do with the status it has to have.
func (a *api) want(code int, method, path string, in, out any) {
	a.t.Helper()
	got, body := a.doBody(method, path, in)
	if got != code {
		a.t.Fatalf("%s %s: %d %s, want %d", method, path, got, body, code)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			a.t.Fatalf("%s %s: %v in %s", method, path, err, body)
		}
	}
}

func (a *api) write(id, name, text string) {
	a.t.Helper()
	if err := a.sandbox(id).WriteFile(a.t.Context(), name, []byte(text)); err != nil {
		a.t.Fatal(err)
	}
}

// read is "" for a file that is not there.
func (a *api) read(id, name string) string {
	a.t.Helper()
	b, err := a.sandbox(id).ReadFile(a.t.Context(), name)
	if err != nil && !strings.Contains(err.Error(), "no such file") {
		a.t.Fatal(err)
	}
	return string(b)
}

func (a *api) shell(id, script string) string {
	a.t.Helper()
	res, err := a.sandbox(id).Exec(a.t.Context(), proto.ExecRequest{Shell: script})
	if err != nil {
		a.t.Fatal(err)
	}
	return res.Stdout
}

func TestNamedSnapshots(t *testing.T) {
	data := t.TempDir()
	_, c := start(t, app.Config{DataDir: data})
	var sb proto.Sandbox
	c.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{
		Env: map[string]string{"K": "v"}, Metadata: map[string]string{"team": "x"}}, &sb)
	c.write(sb.ID, "/a.txt", "one")
	c.write(sb.ID, "/dir/b.txt", "two")

	at := "/v1/sandboxes/" + sb.ID
	var sn proto.Snapshot
	c.want(http.StatusCreated, "POST", at+"/snapshots", proto.SaveSnapshotRequest{Name: "base", RootOnly: true}, &sn)
	if sn.Name != "base" || sn.State != proto.SnapshotReady || !sn.RootOnly || sn.SandboxID != sb.ID || sn.SizeBytes == 0 || sn.Runtime != "local" {
		t.Errorf("%+v", sn)
	}
	c.want(http.StatusConflict, "POST", at+"/snapshots", proto.SaveSnapshotRequest{Name: "base"}, nil)
	for _, bad := range []string{"", "Base", "a b", "../x", strings.Repeat("a", 64), sn.ID} {
		c.want(http.StatusBadRequest, "POST", at+"/snapshots", proto.SaveSnapshotRequest{Name: bad}, nil)
	}
	c.want(http.StatusNotFound, "POST", "/v1/sandboxes/sbgone/snapshots", proto.SaveSnapshotRequest{Name: "x"}, nil)

	for _, ref := range []string{"base", sn.ID} {
		var got proto.Snapshot
		if c.want(http.StatusOK, "GET", "/v1/snapshots/"+ref, nil, &got); got.ID != sn.ID {
			t.Errorf("%s: %+v", ref, got)
		}
	}
	names := func(path string) (out []string) {
		t.Helper()
		var l []proto.FileEntry
		c.want(http.StatusOK, "GET", "/v1/snapshots/base/files?path="+url.QueryEscape(path), nil, &l)
		for _, f := range l {
			out = append(out, f.Name)
		}
		return out
	}
	if l := names("/dir"); !slices.Equal(l, []string{"b.txt"}) {
		t.Errorf("files of /dir: %v", l)
	}
	if l := names(""); !slices.Contains(l, "a.txt") || !slices.Contains(l, "dir") {
		t.Errorf("files of /: %v", l)
	}
	c.want(http.StatusNotFound, "GET", "/v1/snapshots/base/files?path=/nothing", nil, nil)
	c.want(http.StatusBadRequest, "GET", "/v1/snapshots/base/files?path=/a.txt", nil, nil)

	// In place: the files change and the sandbox stays who it is.
	var url1, url2 map[string]string
	c.want(http.StatusOK, "GET", at+"/preview/8000", nil, &url1)
	c.write(sb.ID, "/a.txt", "broken")
	c.write(sb.ID, "/new.txt", "later")
	c.want(http.StatusNotFound, "POST", at+"/restore", proto.RestoreRequest{Snapshot: "gone"}, nil)
	c.want(http.StatusBadRequest, "POST", at+"/restore", proto.RestoreRequest{}, nil)
	var back proto.Sandbox
	c.want(http.StatusOK, "POST", at+"/restore", proto.RestoreRequest{Snapshot: "base"}, &back)
	if back.ID != sb.ID || back.State != proto.StateRunning || !maps.Equal(back.Metadata, sb.Metadata) {
		t.Errorf("%+v", back)
	}
	if a, b, n := c.read(sb.ID, "/a.txt"), c.read(sb.ID, "/dir/b.txt"), c.read(sb.ID, "/new.txt"); a != "one" || b != "two" || n != "" {
		t.Errorf("restored: %q %q %q", a, b, n)
	}
	if got := c.shell(sb.ID, `printf "$SAFEPIT_SANDBOX_ID $K"`); got != sb.ID+" v" {
		t.Errorf("environment after a restore: %q", got)
	}
	if c.want(http.StatusOK, "GET", at+"/preview/8000", nil, &url2); url1["url"] == "" || url1["url"] != url2["url"] {
		t.Errorf("preview: %v, then %v", url1, url2)
	}

	// New ones, also when the sandbox is gone.
	c.want(http.StatusNoContent, "DELETE", at, nil, nil)
	c.want(http.StatusBadRequest, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: "base", Template: "base"}, nil)
	c.want(http.StatusNotFound, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: "gone"}, nil)
	var made proto.Sandbox
	c.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: "base", Env: map[string]string{"K": "w"}}, &made)
	if got := c.read(made.ID, "/a.txt"); got != "one" {
		t.Errorf("a new sandbox has %q", got)
	}
	if got := c.shell(made.ID, `printf "$SAFEPIT_SANDBOX_ID $K"`); got != made.ID+" w" {
		t.Errorf("its environment: %q", got)
	}

	c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+made.ID+"/snapshots", proto.SaveSnapshotRequest{Name: "second"}, nil)
	var list []proto.Snapshot
	if c.want(http.StatusOK, "GET", "/v1/snapshots", nil, &list); len(list) != 2 || list[0].Name != "base" || list[1].Name != "second" || list[1].RootOnly {
		t.Errorf("%+v", list)
	}
	c.want(http.StatusNoContent, "DELETE", "/v1/snapshots/base", nil, nil)
	c.want(http.StatusNotFound, "DELETE", "/v1/snapshots/base", nil, nil)
	c.want(http.StatusNotFound, "GET", "/v1/snapshots/"+sn.ID+"/files", nil, nil)
	if left, _ := filepath.Glob(filepath.Join(data, "snapshots", "snapshots", sn.ID, "*")); len(left) != 0 {
		t.Errorf("left on the disk: %v", left)
	}
	if kept, _ := filepath.Glob(filepath.Join(data, "snapshots", "snapshots", list[1].ID, "*")); len(kept) == 0 {
		t.Error("the other snapshot went too")
	}
}

// The snapshots are there after a restart, unlike the sandboxes of the local
// runtime.
func TestNamedSnapshotsOutliveTheServer(t *testing.T) {
	cfg := app.Config{DataDir: t.TempDir()}
	a, c := start(t, cfg)
	var sb proto.Sandbox
	c.want(http.StatusCreated, "POST", "/v1/sandboxes", nil, &sb)
	c.write(sb.ID, "/a.txt", "one")
	c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/snapshots", proto.SaveSnapshotRequest{Name: "base"}, nil)
	a.Close()
	key := c.key // shown once
	_, c = start(t, cfg)
	c.key = key
	c.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: "base"}, &sb)
	if got := c.read(sb.ID, "/a.txt"); got != "one" {
		t.Errorf("the file has %q", got)
	}
}

func TestImportImage(t *testing.T) {
	data := t.TempDir()
	_, c := start(t, app.Config{DataDir: data, EgressAllowPrivate: true})
	ref := ocitest.Image(t, []string{"FROM_IMAGE=1", "BOTH=image"}, map[string]string{"app/main.txt": "hello"})
	done := func(name string) proto.Snapshot {
		t.Helper()
		var sn proto.Snapshot
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			c.want(http.StatusOK, "GET", "/v1/snapshots/"+name, nil, &sn)
			if sn.State != proto.SnapshotCreating {
				return sn
			}
			if time.Now().After(deadline) {
				t.Fatalf("still %+v", sn)
			}
		}
	}
	c.want(http.StatusBadRequest, "POST", "/v1/snapshots/import", proto.ImportSnapshotRequest{Image: "Not An Image", Name: "img"}, nil)
	c.want(http.StatusBadRequest, "POST", "/v1/snapshots/import", proto.ImportSnapshotRequest{Image: ref, Name: "No"}, nil)
	c.want(http.StatusBadRequest, "POST", "/v1/snapshots/import", proto.ImportSnapshotRequest{Image: ref, Name: "img", Template: "gone"}, nil)

	var sn proto.Snapshot
	c.want(http.StatusAccepted, "POST", "/v1/snapshots/import", proto.ImportSnapshotRequest{Image: strings.TrimSuffix(ref, "1") + "2", Name: "img"}, &sn)
	if sn.State != proto.SnapshotCreating || sn.Image == "" {
		t.Errorf("%+v", sn)
	}
	failed := done("img")
	if failed.State != proto.SnapshotError || !strings.Contains(failed.Error, "image") {
		t.Errorf("a tag that is not there: %+v", failed)
	}
	c.want(http.StatusConflict, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: "img"}, nil)

	// The name of one that failed is free.
	c.want(http.StatusAccepted, "POST", "/v1/snapshots/import", proto.ImportSnapshotRequest{Image: ref, Name: "img"}, nil)
	if sn = done("img"); sn.State != proto.SnapshotReady || !sn.RootOnly || sn.SizeBytes == 0 || sn.ID == failed.ID {
		t.Fatalf("%+v", sn)
	}
	var sb proto.Sandbox
	c.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: "img", Env: map[string]string{"BOTH": "mine"}}, &sb)
	if got := c.read(sb.ID, "/app/main.txt"); got != "hello" {
		t.Errorf("the file has %q", got)
	}
	if got := c.shell(sb.ID, `printf "$FROM_IMAGE $BOTH"`); got != "1 mine" {
		t.Errorf("environment: %q", got)
	}
	if left, _ := os.ReadDir(filepath.Join(data, "work")); len(left) != 0 {
		t.Errorf("left on the disk: %v", left)
	}
}

func TestForkCount(t *testing.T) {
	data := t.TempDir()
	_, c := start(t, app.Config{DataDir: data, MaxSandboxesPerOwner: 6})
	var sb proto.Sandbox
	c.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Metadata: map[string]string{"team": "x"}}, &sb)
	c.write(sb.ID, "/a.txt", "one")
	fork := "/v1/sandboxes/" + sb.ID + "/fork"
	ids := func(query string) (out []string) {
		t.Helper()
		var l []proto.Sandbox
		c.want(http.StatusOK, "GET", "/v1/sandboxes"+query, nil, &l)
		for _, sb := range l {
			out = append(out, sb.ID)
		}
		slices.Sort(out)
		return out
	}

	var one proto.Sandbox // as it always was, but for the mark
	c.want(http.StatusCreated, "POST", fork, nil, &one)
	if want := map[string]string{"team": "x", proto.ForkOf: sb.ID}; !maps.Equal(one.Metadata, want) {
		t.Errorf("metadata %v, want %v", one.Metadata, want)
	}
	c.want(http.StatusBadRequest, "POST", fork, map[string]any{"count": 11}, nil)
	c.want(http.StatusBadRequest, "POST", fork, map[string]any{"count": -1}, nil)
	c.want(http.StatusBadRequest, "POST", fork, map[string]any{"count": 2, "elsewhere": "yes"}, nil)
	// All of them or none: there is room for four more.
	c.want(http.StatusTooManyRequests, "POST", fork, proto.ForkRequest{Count: 5}, nil)
	if l := ids(""); len(l) != 2 {
		t.Fatalf("after a refusal: %v", l)
	}

	var got []proto.Sandbox
	c.want(http.StatusCreated, "POST", fork, proto.ForkRequest{Count: 3, Metadata: map[string]string{"run": "7", proto.ForkOf: "a lie"}}, &got)
	if len(got) != 3 {
		t.Fatalf("%+v", got)
	}
	want := []string{one.ID}
	for _, f := range got {
		want = append(want, f.ID)
		if f.State != proto.StateRunning || !maps.Equal(f.Metadata, map[string]string{"run": "7", proto.ForkOf: sb.ID}) {
			t.Errorf("%+v", f)
		}
		if text, id := c.read(f.ID, "/a.txt"), c.shell(f.ID, `printf "$SAFEPIT_SANDBOX_ID"`); text != "one" || id != f.ID {
			t.Errorf("%s: file %q, id %q", f.ID, text, id)
		}
		c.write(f.ID, "/a.txt", f.ID)
	}
	if text := c.read(sb.ID, "/a.txt"); text != "one" {
		t.Errorf("the forks write in the source: %q", text)
	}
	slices.Sort(want)
	of := url.QueryEscape(proto.ForkOf + "=" + sb.ID)
	for _, q := range []string{"?meta=" + of, "?limit=100&meta=" + of} {
		if l := ids(q); !slices.Equal(l, want) {
			t.Errorf("%s: %v, want %v", q, l, want)
		}
	}
	if l := ids("?meta=" + of + "&meta=" + url.QueryEscape("run=7")); len(l) != 3 {
		t.Errorf("both keys: %v", l)
	}
	if l := ids("?meta=" + url.QueryEscape("run=8")); len(l) != 0 {
		t.Errorf("another value: %v", l)
	}
	c.want(http.StatusBadRequest, "GET", "/v1/sandboxes?meta=run", nil, nil)

	var last []proto.Sandbox // a list of one, when a count was asked for
	if c.want(http.StatusCreated, "POST", fork, proto.ForkRequest{Count: 1}, &last); len(last) != 1 {
		t.Errorf("%+v", last)
	}
	assertNoSnapshotBlobs(t, filepath.Join(data, "snapshots"))
}

type nodes = []struct {
	id       string
	capacity int
	shared   bool
}

func TestForkCountElsewhere(t *testing.T) {
	env := startMultiNode(t, nodes{{"node1", 2, true}, {"node2", 2, true}, {"node3", 1, true}})
	c := env.api
	var sb proto.Sandbox
	c.want(http.StatusCreated, "POST", "/v1/sandboxes", nil, &sb)
	c.write(sb.ID, "/a.txt", "one")
	fork := "/v1/sandboxes/" + sb.ID + "/fork"
	code, body := c.doBody("POST", fork, proto.ForkRequest{Count: 3})
	if code != http.StatusConflict || !strings.Contains(string(body), "room for 1 of the 3") {
		t.Errorf("without elsewhere: %d %s", code, body)
	}
	code, body = c.doBody("POST", fork, proto.ForkRequest{Count: 5, Elsewhere: proto.ForkElsewhere})
	if code != http.StatusConflict || !strings.Contains(string(body), "for 3 more") {
		t.Errorf("more than all have: %d %s", code, body)
	}
	var got []proto.Sandbox
	c.want(http.StatusCreated, "POST", fork, proto.ForkRequest{Count: 4, Elsewhere: proto.ForkElsewhere}, &got)
	on := map[string]int{}
	for _, f := range got {
		on[f.NodeID]++
		if text, id := c.read(f.ID, "/a.txt"), c.shell(f.ID, `printf "$SAFEPIT_SANDBOX_ID"`); text != "one" || id != f.ID || f.Metadata[proto.ForkOf] != sb.ID {
			t.Errorf("%+v: file %q, id %q", f, text, id)
		}
	}
	if want := map[string]int{"node1": 1, "node2": 2, "node3": 1}; !maps.Equal(on, want) {
		t.Errorf("on %v, want %v", on, want)
	}
	assertNoSnapshotBlobs(t, env.snapshotDir)
}

// One that fails takes the others along, on every node.
func TestForkCountElsewhereRollsBack(t *testing.T) {
	failing := func() runtime.Runtime {
		l, err := runtime.NewLocal("")
		if err != nil {
			t.Fatal(err)
		}
		return &failRestoreRuntime{Local: l}
	}
	env := startMultiNode(t, nodes{{"node1", 2, true}, {"node2", 2, true}}, nil, failing)
	c := env.api
	var sb proto.Sandbox
	c.want(http.StatusCreated, "POST", "/v1/sandboxes", nil, &sb)
	if code, body := c.doBody("POST", "/v1/sandboxes/"+sb.ID+"/fork", proto.ForkRequest{Count: 3, Elsewhere: proto.ForkElsewhere}); code < 500 {
		t.Errorf("%d %s", code, body)
	}
	assertNoSnapshotBlobs(t, env.snapshotDir)
	var list []proto.Sandbox
	if c.want(http.StatusOK, "GET", "/v1/sandboxes", nil, &list); len(list) != 1 || list[0].ID != sb.ID {
		t.Errorf("%+v", list)
	}
	// The places are free again.
	c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/fork", proto.ForkRequest{Count: 1}, nil)
}

// What is in the shared store is for all its nodes; what is on one node, for
// that one.
func TestSnapshotsOnSeveralNodes(t *testing.T) {
	for _, shared := range []bool{true, false} {
		env := startMultiNode(t, nodes{{"node1", 2, shared}, {"node2", 2, shared}})
		c := env.api
		var sb proto.Sandbox
		c.want(http.StatusCreated, "POST", "/v1/sandboxes", nil, &sb)
		c.write(sb.ID, "/a.txt", "one")
		var sn proto.Snapshot
		c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/snapshots", proto.SaveSnapshotRequest{Name: "base"}, &sn)
		if sn.Shared != shared || sn.NodeID != "node1" {
			t.Errorf("%+v", sn)
		}
		var other proto.Sandbox // node2 is the less busy one
		c.want(http.StatusCreated, "POST", "/v1/sandboxes", nil, &other)
		if other.NodeID != "node2" {
			t.Fatalf("on %s", other.NodeID)
		}
		req := proto.RestoreRequest{Snapshot: "base"}
		if shared {
			c.want(http.StatusOK, "POST", "/v1/sandboxes/"+other.ID+"/restore", req, nil)
			if got := c.read(other.ID, "/a.txt"); got != "one" {
				t.Errorf("the file has %q", got)
			}
			var l []proto.Sandbox
			for range 2 {
				var sb proto.Sandbox
				c.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: "base"}, &sb)
				l = append(l, sb)
			}
			if l[0].NodeID == l[1].NodeID {
				t.Errorf("both on %s", l[0].NodeID)
			}
			continue
		}
		c.want(http.StatusConflict, "POST", "/v1/sandboxes/"+other.ID+"/restore", req, nil)
		var made proto.Sandbox
		if c.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: "base"}, &made); made.NodeID != "node1" {
			t.Errorf("on %s", made.NodeID)
		}
		// node2 has room, but not the files.
		c.want(http.StatusServiceUnavailable, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: "base"}, nil)
	}
}
