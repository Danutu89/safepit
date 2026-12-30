package gateway

import (
	"net/http"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// GET /v1/me counts in the store. That must be what a look at every sandbox
// gives, as in the list of the same key.
func TestMeCountsWhatTheListHas(t *testing.T) {
	for name, open := range map[string]func(t *testing.T) store.Store{
		"memory": func(t *testing.T) store.Store { return store.NewMemory() },
		"sqlite": func(t *testing.T) store.Store {
			st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			return st
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t, open(t), nil)
			s.addAdmin()
			ctx, st := t.Context(), s.cfg.Store
			s.addNode(http.NotFoundHandler())
			s.addKey("limited", &proto.KeyPolicy{MaxConcurrent: 1}, "")
			s.addKey("unused", &proto.KeyPolicy{}, "")
			forEmpty := proto.HeaderOwner + ": empty"

			look := func(when string, want map[string]int) {
				t.Helper()
				for who, n := range want {
					c := caller{owner: "a", keyID: "key" + who, policy: &proto.KeyPolicy{}}
					var me proto.Me
					switch who {
					case "a", "b":
						c = caller{owner: who, keyID: s.keyID(who)}
						me = decode[proto.Me](t, s.want(200, who, "GET", "/v1/me", ""))
					case "admin":
						c = caller{owner: "a"}
						me = admIn[proto.Me](s, 200, "GET", "/v1/me", "", proto.HeaderOwner+": a")
					case "empty":
						c = caller{owner: who}
						me = admIn[proto.Me](s, 200, "GET", "/v1/me", "", forEmpty)
					default:
						me = decode[proto.Me](t, s.want(200, who, "GET", "/v1/me", ""))
					}
					list, err := s.listSandboxes(ctx, c)
					if err != nil {
						t.Fatal(err)
					}
					live := 0
					for _, sb := range list {
						if sb.State != proto.StateLost {
							live++
						}
					}
					if me.Sandboxes != n || live != n {
						t.Errorf("%s, %s: %d sandboxes and %d in the list, want %d", when, who, me.Sandboxes, live, n)
					}
					if use := me.Owner.InUse; (use == nil) != (c.policy != nil) || use != nil && use.Sandboxes != n {
						t.Errorf("%s, %s: in use %+v, want %d", when, who, use, n)
					}
				}
			}
			look("none", map[string]int{"a": 0, "b": 0, "admin": 0, "empty": 0, "limited": 0, "unused": 0})

			now := time.Now().UTC()
			add := func(id, owner, key, state string) {
				t.Helper()
				if err := st.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: owner, APIKeyID: key, TemplateID: "base", NodeID: "n1",
					Runtime: "local", State: state, CreatedAt: now}); err != nil {
					t.Fatal(err)
				}
			}
			states := []string{proto.StateCreating, proto.StateRunning, proto.StatePaused, proto.StateHibernated, "error", proto.StateLost}
			for _, state := range states {
				add("a-"+state, "a", s.keyID("a"), state)
				add("l-"+state, "a", "keylimited", state)
				add("n-"+state, "a", "", state) // made through the admin API
				add("b-"+state, "b", s.keyID("b"), state)
				add("gone-"+state, "a", "keylimited", state)
				if err := st.DeleteSandbox(ctx, "gone-"+state); err != nil {
					t.Fatal(err)
				}
			}
			all := map[string]int{"a": 15, "b": 5, "admin": 15, "empty": 0, "limited": 5, "unused": 0}
			look("one in each state", all)

			// One that waits for a place is none yet.
			q := store.QueuedSandbox{Sandbox: store.Sandbox{ID: "q1", OwnerID: "a", APIKeyID: "keylimited", TemplateID: "base", State: store.StateQueued, CreatedAt: now},
				Request: "{}", ExpiresAt: now.Add(time.Hour)}
			if ok, err := st.EnqueueSandbox(ctx, q, store.Quota{Owner: 1}); err != nil || !ok {
				t.Fatal(ok, err)
			}
			look("one waits", all)
			if me := decode[proto.Me](t, s.want(200, "a", "GET", "/v1/me", "")); me.Owner.InUse.Queued != 1 {
				t.Errorf("queued: %+v", me.Owner.InUse)
			}

			if _, err := st.MarkSandboxLost(ctx, "l-running", ""); err != nil {
				t.Fatal(err)
			}
			look("one more lost", map[string]int{"a": 14, "admin": 14, "limited": 4, "b": 5})

			// The rest of the answer stays as it is.
			me := decode[proto.Me](t, s.want(200, "limited", "GET", "/v1/me", ""))
			me.Version = ""
			if want := (proto.Me{OwnerID: "a", KeyID: "keylimited", KeyName: "limited", Sandboxes: 4,
				Limits: &proto.KeyPolicy{MaxConcurrent: 1}, Owner: &proto.MeOwner{}}); !reflect.DeepEqual(me, want) {
				t.Errorf("%+v, want %+v", me, want)
			}
		})
	}
}
