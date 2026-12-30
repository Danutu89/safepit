//go:build linux

package node

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// The services are there before the template's own services start, which may
// connect to them at once.
func TestHostServicesBeforeStartHooks(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	rt.prepare = func(root string) {
		put(t, root, "etc/safepit/start.d/10-app", "#!/bin/sh\n[ -S run/db.sock ] && echo yes >seen || echo no >seen\n", 0o755)
	}
	req := proto.NodeCreateRequest{ID: "sb1", Services: forOwner("o1", dbService)}
	if _, err := n.Create(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if spec := rt.spec("sb1"); !spec.HoldStart {
		t.Error("the runtime may start them before")
	}
	for end := time.Now().Add(10 * time.Second); text(rt.root("sb1"), "seen") == "missing" && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	if got := text(rt.root("sb1"), "seen"); got != "yes\n" {
		t.Errorf("the start hook saw the socket: %q", got)
	}
}

func TestHostServicesOfARebuiltSandbox(t *testing.T) {
	n, rt := newRebuildNode(t, Config{})
	req := proto.NodeCreateRequest{ID: "sb1", Services: forOwner("o1", dbService)}
	req.Services.Table = table(1, proto.HostSocket{Name: "db", Socket: hostSocket(t, "db"), Owners: []string{"o1"}})
	if _, err := n.Create(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	old := talk(t, filepath.Join(rt.root("sb1"), "run/db.sock"), "db")
	if _, err := n.Rebuild("sb1", proto.RebuildRequest{}); err != nil {
		t.Fatal(err)
	}
	if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildDone {
		t.Fatalf("%+v", r)
	}
	talk(t, filepath.Join(rt.root("sb1-b"), "run/db.sock"), "db")
	isClosed(t, old, "a connection of the old system")
}
