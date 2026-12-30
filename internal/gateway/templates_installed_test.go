package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A template that no node has the files of can't be started, and who asks what
// there is learns that before trying.
func TestTemplatesSayWhetherTheyAreInstalled(t *testing.T) {
	const old = `{"id":"n"}` // a node that doesn't say
	has := func(names string) string { return `{"id":"n","templates":[` + names + `]}` }
	for name, tc := range map[string]struct {
		nodes  []string // what each says of itself; "" is one that doesn't answer
		state  string
		want   string // base, desktop, docker: yes, no or ? each
		listed string // by the MCP tool
	}{
		"one node":                    {nodes: []string{has(`"base","docker"`)}, want: "yes no yes", listed: "base (default), docker"},
		"two nodes":                   {nodes: []string{has(`"base"`), has(`"docker"`)}, want: "yes no yes", listed: "base (default), docker"},
		"nothing installed":           {nodes: []string{has(``)}, want: "no no no", listed: ""},
		"a node that doesn't say":     {nodes: []string{old}, want: "? ? ?", listed: "base (default), coding-agent, desktop, docker, github-runner, navi, t3os"},
		"one that doesn't say, too":   {nodes: []string{old, has(`"base"`)}, want: "yes ? ?", listed: "base (default), coding-agent, desktop, docker, github-runner, navi, t3os"},
		"a node that doesn't answer":  {nodes: []string{"", has(`"base"`)}, want: "yes ? ?", listed: "base (default), coding-agent, desktop, docker, github-runner, navi, t3os"},
		"no node":                     {want: "? ? ?", listed: "base (default), coding-agent, desktop, docker, github-runner, navi, t3os"},
		"a node that takes no more":   {nodes: []string{has(`"base"`)}, state: "draining", want: "? ? ?", listed: "base (default), coding-agent, desktop, docker, github-runner, navi, t3os"},
		"names nobody asked for, too": {nodes: []string{has(`"base","../x","mine"`)}, want: "yes no no", listed: "base (default)"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t, store.NewMemory(), nil)
			for i, says := range tc.nodes {
				id := "n" + string(rune('1'+i))
				state := "ready"
				if tc.state != "" {
					state = tc.state
				}
				if err := s.cfg.Store.UpsertNode(t.Context(), store.Node{ID: id, Runtime: "gvisor", State: state, Capacity: 9, LastHeartbeat: time.Now()}); err != nil {
					t.Fatal(err)
				}
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if says == "" {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.Write([]byte(says))
				}))
				t.Cleanup(ts.Close)
				s.nodes.put(newNodeConn(id, "tok", ts.URL))
			}
			got := map[string]string{}
			for _, x := range decode[[]proto.TemplateInfo](t, s.want(http.StatusOK, "a", "GET", "/v1/templates", "")) {
				switch {
				case x.Installed == nil:
					got[x.ID] = "?"
				case *x.Installed:
					got[x.ID] = "yes"
				default:
					got[x.ID] = "no"
				}
			}
			if all := got["base"] + " " + got["desktop"] + " " + got["docker"]; all != tc.want {
				t.Errorf("installed: %s, want %s", all, tc.want)
			}
			want := `unknown template "python"; there are: ` + tc.listed
			if tc.listed == "" {
				want = `unknown template "python"; no template is installed on this server`
			}
			if text, failed := s.tool("a", "/mcp", "create_sandbox", `{"template":"python"}`); !failed || text != want {
				t.Errorf("%q, want %q", text, want)
			}
			page := s.call(t.Context(), "", "GET", "/llms.txt", "").Body.String()
			if n := strings.Count(page, "(not installed)"); (n > 0) != strings.Contains(tc.want, "no") {
				t.Errorf("/llms.txt says it of %d templates", n)
			}
		})
	}
}

// A template that is known, but that the node of the sandbox doesn't have.
func TestMCPTemplateThatIsNotInstalled(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	if err := s.cfg.Store.UpsertNode(t.Context(), store.Node{ID: "n1", Runtime: "gvisor", State: "ready", Capacity: 9, LastHeartbeat: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/info" {
			w.Write([]byte(`{"templates":["base"]}`))
			return
		}
		writeJSON(w, http.StatusInternalServerError, proto.Error{Error: `template "docker" is not installed on the node`})
	}))
	t.Cleanup(ts.Close)
	s.nodes.put(newNodeConn("n1", "tok", ts.URL))
	text, failed := s.tool("a", "/mcp", "create_sandbox", `{"template":"docker"}`)
	if !failed || !strings.HasSuffix(text, `template "docker" is not installed on the node; there are: base (default)`) {
		t.Errorf("%v %q", failed, text)
	}
}
