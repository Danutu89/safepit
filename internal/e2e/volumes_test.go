package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// volumeRuntime is local with volumes: directories, which a sandbox gets as a
// link. What the agent of a VM does with its disks, this does in its place.
type volumeRuntime struct {
	*runtime.Local
	dir  string
	base string // of the sandboxes

	mu   sync.Mutex
	used map[string]string // volume -> sandbox
	has  map[string]string // sandbox -> volume
}

func (r *volumeRuntime) CreateVolume(_ context.Context, id string, _ int) error {
	return os.Mkdir(filepath.Join(r.dir, id), 0o755)
}

func (r *volumeRuntime) GrowVolume(id string, _ int) error { return r.free(id) }

func (r *volumeRuntime) DeleteVolume(id string) error {
	if err := r.free(id); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(r.dir, id))
}

func (r *volumeRuntime) free(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.used[id] != "" {
		return runtime.ErrVolumeInUse
	}
	return nil
}

func (r *volumeRuntime) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	r.mu.Lock()
	for _, v := range spec.Volumes {
		if r.used[v.ID] != "" {
			r.mu.Unlock()
			return nil, runtime.ErrVolumeInUse
		}
		r.used[v.ID], r.has[spec.ID] = spec.ID, v.ID
	}
	r.mu.Unlock()
	return r.Local.Create(ctx, spec)
}

func (r *volumeRuntime) Destroy(ctx context.Context, id string) error {
	err := r.Local.Destroy(ctx, id)
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.used, r.has[id])
	delete(r.has, id)
	return err
}

// Dial answers a request about the volume by itself, and connects any other one
// to the agent.
func (r *volumeRuntime) Dial(ctx context.Context, id string, port uint32) (net.Conn, error) {
	to, err := r.Local.Dial(ctx, id, port)
	if err != nil {
		return nil, err
	}
	near, far := net.Pipe()
	go func() {
		defer far.Close()
		defer to.Close()
		in, back := bufio.NewReader(far), bufio.NewReader(to)
		for {
			req, err := http.ReadRequest(in)
			if err != nil {
				return
			}
			var resp *http.Response
			if strings.HasPrefix(req.URL.Path, "/v1/system/volume/") {
				resp = r.volume(id, req)
			} else {
				if req.Write(to) != nil {
					return
				}
				if resp, err = http.ReadResponse(back, req); err != nil {
					return
				}
			}
			if resp.Write(far) != nil {
				return
			}
		}
	}()
	return near, nil
}

func (r *volumeRuntime) volume(id string, req *http.Request) *http.Response {
	var v proto.GuestVolumeRequest
	_ = json.NewDecoder(req.Body).Decode(&v)
	r.mu.Lock()
	defer r.mu.Unlock()
	rec := httptest.NewRecorder()
	rec.WriteHeader(http.StatusNoContent)
	if strings.HasSuffix(req.URL.Path, "/mount") {
		if err := os.Symlink(filepath.Join(r.dir, r.has[id]), filepath.Join(r.base, id, "root", v.Path)); err != nil {
			rec = httptest.NewRecorder()
			http.Error(rec, `{"error":"no link"}`, http.StatusInternalServerError)
		}
	}
	return rec.Result()
}

func TestVolumeOutlivesItsSandboxes(t *testing.T) {
	base, dir := t.TempDir(), t.TempDir()
	env := startMultiNode(t, []struct {
		id       string
		capacity int
		shared   bool
	}{{"node1", 9, false}, {"node2", 9, false}}, nil, func() runtime.Runtime {
		l, err := runtime.NewLocal(base)
		if err != nil {
			t.Fatal(err)
		}
		return &volumeRuntime{Local: l, dir: dir, base: base, used: map[string]string{}, has: map[string]string{}}
	})
	c := env.api
	var v proto.Volume
	c.want(201, "POST", "/v1/volumes", proto.CreateVolumeRequest{Name: "site", SizeMiB: 64}, &v)
	if v.NodeID != "node2" { // the other one has no volumes
		t.Fatalf("%+v", v)
	}
	with := proto.CreateSandboxRequest{Volumes: []proto.VolumeMount{{Volume: "site", Path: "/data"}}}
	var one, two proto.Sandbox
	c.want(201, "POST", "/v1/sandboxes", with, &one)
	if one.NodeID != "node2" || len(one.Volumes) != 1 || one.Volumes[0].Volume != v.ID {
		t.Fatalf("%+v", one)
	}
	c.shell(one.ID, "echo kept > data/index.html")
	c.want(409, "POST", "/v1/sandboxes", with, nil)
	c.want(409, "DELETE", "/v1/volumes/site", nil, nil)
	c.want(409, "POST", "/v1/sandboxes/"+one.ID+"/fork", nil, nil)
	c.want(200, "POST", "/v1/sandboxes/"+one.ID+"/pause", nil, nil)
	c.want(409, "POST", "/v1/sandboxes", with, nil)
	c.want(204, "DELETE", "/v1/sandboxes/"+one.ID, nil, nil)
	c.want(200, "PATCH", "/v1/volumes/site", proto.UpdateVolumeRequest{SizeMiB: 128}, &v)

	c.want(201, "POST", "/v1/sandboxes", with, &two)
	if got := c.shell(two.ID, "cat data/index.html"); got != "kept\n" {
		t.Fatalf("the next sandbox reads %q", got)
	}
	c.want(204, "DELETE", "/v1/sandboxes/"+two.ID, nil, nil)
	c.want(204, "DELETE", "/v1/volumes/site", nil, nil)
	c.want(404, "GET", "/v1/volumes/site", nil, nil)
	if l, err := os.ReadDir(dir); err != nil || len(l) != 0 {
		t.Fatalf("left %v, %v", l, err)
	}
}
