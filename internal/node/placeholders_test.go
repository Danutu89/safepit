package node

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func withLogin(data string) *proto.EgressPolicy {
	return &proto.EgressPolicy{Credentials: []proto.Credential{{
		Domain: "api.test", Header: "Authorization", Value: "Bearer the-real-one", Allow: true,
		Files: []proto.PlaceholderFile{{Path: ".codex/auth.json", Data: data}},
	}}}
}

// The placeholder is there from the start, in a copy, and after a sleep in
// which the policy changed.
func TestPlaceholderFilesFollowThePolicy(t *testing.T) {
	d := newHostDisk(t)
	n, rt, _ := d.start(t, Config{})
	ctx := t.Context()
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb1", Template: "base", Egress: withLogin("one")}); err != nil {
		t.Fatal(err)
	}
	is := func(id, want string) {
		t.Helper()
		if got := guestAuth(rt, id); got != want {
			t.Errorf("%s has %q, want %q", id, got, want)
		}
	}
	is("sb1", "one")
	if _, err := n.ForkAs(ctx, "sb1", proto.NodeForkRequest{NewID: "sb2", Egress: withLogin("copy")}); err != nil {
		t.Fatal(err)
	}
	is("sb2", "copy")
	if err := n.SetEgress("sb1", *withLogin("two")); err != nil {
		t.Fatal(err)
	}
	is("sb1", "two")

	hibernate(t, n, "sb1")
	if err := n.SetEgress("sb1", *withLogin("three")); err != nil {
		t.Fatal(err)
	}
	d = d.crashed(t)
	n, rt, _ = d.start(t, Config{}) // the record has it too
	if _, err := n.Resume(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	is("sb1", "three")
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if st, err := os.Stat(filepath.Join(rt.guests["sb1"].dir, "root/.codex/auth.json")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", st, err)
	}
}
