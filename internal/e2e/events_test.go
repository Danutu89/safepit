package e2e

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The events of a real sandbox, whose node is connected to replica A, as a
// service reads them from replica B: what the gateway did, and what the node.
func TestEventsAcrossReplicas(t *testing.T) {
	h := startHA(t, haOpts{})
	token, prefix := gateway.NewAdminToken()
	if err := h.a.Store.CreateAdminToken(h.ctx, store.AdminToken{ID: gateway.NewAdminID(), Hash: store.HashKey(token), Prefix: prefix, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	admin := func(a *app.App, method, path, body, actor string) string {
		t.Helper()
		req := httptest.NewRequestWithContext(h.ctx, method, "http://admin.local"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if actor != "" {
			req.Header.Set(proto.HeaderOwner, "o1")
			req.Header.Set(proto.HeaderActor, actor)
		}
		rec := httptest.NewRecorder()
		a.Gateway.AdminHandler().ServeHTTP(rec, req)
		if rec.Code >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}

	id := createSandbox(t, h.apiA)
	got, after := []string{}, "0"
	next := func(want string) {
		t.Helper()
		var p proto.EventPage
		if err := json.Unmarshal([]byte(admin(h.b, "GET", "/admin/v1/events?limit=1&wait_sec=20&after="+after, "", "")), &p); err != nil || len(p.Events) != 1 {
			t.Fatalf("after %v: %+v %v, want %s", got, p, err, want)
		}
		ev := p.Events[0]
		after = p.Cursor
		s := strings.TrimSpace(ev.Type + " " + ev.Data.Reason + " " + ev.Data.Actor)
		if got = append(got, s); s != want || ev.Data.SandboxID != id || ev.OwnerID != "o1" || ev.Data.Reconciled {
			t.Fatalf("%v: the last should be %q: %+v", got, want, ev)
		}
	}
	next("sandbox.created create")
	next("sandbox.started create")
	// Replica B reaches the node through A.
	admin(h.b, "POST", "/v1/sandboxes/"+id+"/pause", "", "user_1")
	next("sandbox.paused user user_1")
	if code := h.apiA.do("POST", "/v1/sandboxes/"+id+"/resume", nil, nil); code != http.StatusOK {
		t.Fatal(code)
	}
	next("sandbox.started")
	admin(h.b, "DELETE", "/v1/sandboxes/"+id, "", "user_2")
	next("sandbox.deleted user user_2")
}
