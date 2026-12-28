package node

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

type templatedRuntime struct {
	*hookRuntime
	names []string
}

func (r templatedRuntime) Templates() ([]string, error) { return r.names, nil }

// The gateway asks a node which templates it can start. A runtime that needs no
// files for them doesn't say, as an older node.
func TestInfoSaysWhichTemplatesThereAre(t *testing.T) {
	ask := func(n *Node) map[string]any {
		t.Helper()
		n.SetToken("tok")
		r := httptest.NewRequest("GET", "/internal/v1/info", nil)
		r.Header.Set(proto.HeaderNodeToken, "tok")
		w := httptest.NewRecorder()
		n.Handler().ServeHTTP(w, r)
		var info map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return info
	}
	n, rt := newHookNode(t, Config{})
	if names, ok := ask(n)["templates"]; ok {
		t.Errorf("a runtime without templates: %v", names)
	}
	for _, names := range [][]string{{"base", "docker"}, {}} {
		n.cfg.Runtime = templatedRuntime{rt, names}
		got, ok := ask(n)["templates"].([]any)
		if !ok || !slices.EqualFunc(got, names, func(a any, b string) bool { return a == b }) {
			t.Errorf("%v, want %v", got, names)
		}
	}
}
