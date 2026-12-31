package node

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// A node says its labels when it registers, and warns when others count.
func TestRegisterWithLabels(t *testing.T) {
	rt, err := runtime.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mine := proto.NodeLabels{"kind": "vm"}
	for name, c := range map[string]struct {
		here, there proto.NodeLabels
		warns       string
	}{
		"the same":            {mine, proto.NodeLabels{"kind": "vm"}, ""},
		"others":              {mine, proto.NodeLabels{"kind": "metal"}, "gateway has other labels"},
		"an older gateway":    {mine, nil, "gateway has no labels"},
		"none were asked for": {nil, proto.NodeLabels{"kind": "metal"}, ""},
	} {
		var got proto.RegisterNodeRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&got)
			_ = json.NewEncoder(w).Encode(proto.RegisterNodeResponse{NodeToken: "t", Labels: c.there})
		}))
		var log bytes.Buffer
		n := New(Config{ID: "n", Runtime: rt, Labels: c.here, Logger: slog.New(slog.NewTextHandler(&log, nil))})
		_, err := n.Register(t.Context(), JoinConfig{GatewayURL: srv.URL, JoinToken: "j"})
		n.Close()
		srv.Close()
		if err != nil || got.Labels.String() != c.here.String() {
			t.Errorf("%s: it said %v, %v", name, got.Labels, err)
		}
		if out := log.String(); (c.warns == "") == strings.Contains(out, "labels") || !strings.Contains(out, c.warns) {
			t.Errorf("%s: want %q in\n%s", name, c.warns, out)
		}
	}
}
