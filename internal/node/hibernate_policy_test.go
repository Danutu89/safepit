package node

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// What a sandbox may reach after it was hibernated and its node restarted is
// what its owner asked for, and what they left out is decided by the node that
// resumes it.
func TestEgressAfterARestart(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Key") == "injected" {
			io.WriteString(w, "upstream got the key")
		}
	}))
	defer up.Close()
	const (
		reached = "upstream got the key"
		private = "it has a private address"
		clear   = "sent only over https"
		host    = "it leads to the node itself"
	)
	yes, no := true, false
	for name, c := range map[string]struct {
		block        *bool
		https        bool // the credential has no exception for http
		first, next  Config
		withoutField string // removed from the record, as an older Safepit wrote it
		want         string
	}{
		"not said":                             {want: private},
		"not said, first node allowed it":      {first: Config{EgressAllowPrivate: true}, want: private},
		"not said, next node allows it":        {next: Config{EgressAllowPrivate: true}, want: reached},
		"blocked, next node allows by default": {block: &yes, next: Config{EgressAllowPrivate: true}, want: private},
		"allowed":                              {block: &no, want: reached},
		"allowed, credential for https only":   {block: &no, https: true, want: clear},
		"record without block_private":         {block: &no, withoutField: "block_private", want: private},
		"record without allow_http":            {block: &no, withoutField: "allow_http", want: clear},
		"allowed, but it is the node itself":   {block: &no, want: host},
	} {
		t.Run(name, func(t *testing.T) {
			d := newHostDisk(t)
			c.first.EgressHostAccess = true
			// The upstream is on this machine, so a node says no to all of this
			// unless it is told otherwise.
			c.next.EgressHostAccess = c.want != host
			n, _, _ := d.start(t, c.first)
			_, err := n.Create(context.Background(), proto.NodeCreateRequest{ID: "sb1", Egress: &proto.EgressPolicy{
				AllowDomains: []string{"*"}, BlockPrivate: c.block,
				Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "X-Key", Value: "injected", AllowHTTP: !c.https}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			hibernate(t, n, "sb1")
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			if c.withoutField != "" {
				dropFromRecord(t, n, d, "sb1", c.withoutField)
			}

			n2, rt2, _ := d.start(t, c.next)
			if _, err := n2.Resume(context.Background(), "sb1"); err != nil {
				t.Fatal(err)
			}
			resp, err := unixProxyClient(t, filepath.Join(rt2.dir, "sb1.sock")).Get(up.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if (resp.StatusCode == http.StatusOK) != (c.want == reached) || !strings.Contains(string(body), c.want) {
				t.Errorf("%d %q, want %q", resp.StatusCode, body, c.want)
			}
		})
	}
}

// dropFromRecord removes a field of the egress policy or of its credentials
// from a record.
func dropFromRecord(t *testing.T, n *Node, d hostDisk, id, field string) {
	t.Helper()
	key, err := n.records.key(false)
	if err != nil {
		t.Fatal(err)
	}
	edit(t, d.record(id), func(b []byte) []byte {
		plain, err := unseal(key, id, b)
		if err != nil {
			t.Fatal(err)
		}
		var rec map[string]any
		if err := json.Unmarshal(plain, &rec); err != nil {
			t.Fatal(err)
		}
		var drop func(v any) (found bool)
		drop = func(v any) (found bool) {
			switch v := v.(type) {
			case map[string]any:
				_, found = v[field]
				delete(v, field)
				for _, in := range v {
					found = drop(in) || found
				}
			case []any:
				for _, in := range v {
					found = drop(in) || found
				}
			}
			return found
		}
		if !drop(rec) {
			t.Fatalf("the record has no %s", field)
		}
		if plain, err = json.Marshal(rec); err != nil {
			t.Fatal(err)
		}
		if b, err = seal(key, id, plain); err != nil {
			t.Fatal(err)
		}
		return b
	})
}
