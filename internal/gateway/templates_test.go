package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestAdminTemplates(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addAdmin()
	const path = "/admin/v1/templates"
	list := func() (ids []string) {
		for _, x := range admIn[[]proto.TemplateInfo](s, 200, "GET", path, "") {
			ids = append(ids, x.ID)
		}
		return ids
	}
	seeded := len(list())

	got := admIn[proto.TemplateInfo](s, 201, "POST", path, `{"id":"php-8.3","description":"PHP 8.3","vcpus":2,"memory_mib":1024,"disk_mib":8192}`)
	if want := (proto.TemplateInfo{ID: "php-8.3", Description: "PHP 8.3", VCPUs: 2, MemoryMiB: 1024, DiskMiB: 8192}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if got := admIn[proto.TemplateInfo](s, 201, "POST", path, `{"id":"bun"}`); got.VCPUs != 1 || got.MemoryMiB != 512 || got.DiskMiB != 4096 {
		t.Errorf("the default size: %+v", got)
	}
	if n := len(list()); n != seeded+2 {
		t.Errorf("%d templates, want %d", n, seeded+2)
	}
	if page := s.want(200, "", "GET", "/llms.txt", ""); !strings.Contains(page, "`php-8.3`: 2 vCPU, 1024 MiB of memory, 8192 MiB of disk") {
		t.Errorf("/llms.txt: %s", page)
	}

	s.admCode(409, "conflict", "POST", path, `{"id":"bun","vcpus":2}`)
	for id := range templateDescriptions { // base and the others of Safepit
		s.admCode(409, proto.CodeTemplateBuiltIn, "POST", path, `{"id":"`+id+`"}`)
	}
	s.admCode(409, proto.CodeTemplateBuiltIn, "DELETE", path+"/docker", "")
	s.admCode(409, proto.CodeTemplateInUse, "DELETE", path+"/base", "") // the default one
	for _, body := range []string{`{}`, `{"id":"../x"}`, `{"id":"A"}`, `{"id":".x"}`, `{"id":"x","vcpus":-1}`, `{"id":"x","vcpus":1000}`, `{"id":"x","memory_mib":1}`,
		`{"id":"x","disk_mib":1}`, `{"id":"x","description":"a\nb"}`, `{"id":"x","description":"` + strings.Repeat("a", 201) + `"}`, `{"id":"x","from":"/etc/shadow"}`} {
		s.admCode(400, "invalid_request", "POST", path, body)
	}
	s.admCode(400, "invalid_request", "DELETE", path+"/%2e%2e%2fx", "")
	s.admCode(404, "not_found", "DELETE", path+"/ruby", "")

	// An owner has it as the default.
	admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/a", `{"default":{"template":"bun"}}`)
	s.admCode(409, proto.CodeTemplateInUse, "DELETE", path+"/bun", "")
	admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/a", `{"default":{}}`)
	if rec := s.adm("DELETE", path+"/bun", ""); rec.Code != 204 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if got := s.want(400, "a", "POST", "/v1/sandboxes", `{"template":"bun"}`); !strings.Contains(got, "unknown template") {
		t.Error(got)
	}
	// Nothing of it is open to an API key.
	s.want(405, "a", "POST", "/v1/templates", `{"id":"x"}`)
}

// staleTemplates still has the template that was removed since.
type staleTemplates struct{ *store.Memory }

func (staleTemplates) GetTemplate(_ context.Context, id string) (store.Template, error) {
	return store.Template{ID: id, Name: id}, nil
}

// The template goes away between the look at it and the write.
func TestTemplateRemovedMeanwhile(t *testing.T) {
	st := staleTemplates{store.NewMemory()}
	s := newTestServer(t, st, nil)
	s.addAdmin()
	s.addNode(nil)
	if got := s.adm("PATCH", "/admin/v1/owners/a", `{"default":{"template":"gone"}}`); got.Code != 400 || !strings.Contains(got.Body.String(), "unknown template") {
		t.Errorf("the default: %d %s", got.Code, got.Body)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if got := s.call(ctx, "a", "POST", "/v1/snapshots/import", `{"name":"x","image":"alpine","template":"gone"}`); got.Code != 400 || !strings.Contains(got.Body.String(), "unknown template") {
		t.Errorf("the import: %d %s", got.Code, got.Body)
	}
	if l, err := st.ListSnapshots(t.Context(), ""); err != nil || len(l) != 0 {
		t.Errorf("snapshots: %+v, %v", l, err)
	}
}
