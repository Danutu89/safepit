//go:build unix

package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scriptedGVisor runs a shell script in place of runsc, through the real
// exec path (GVisor.Run is nil).
func scriptedGVisor(t *testing.T, script string) *GVisor {
	t.Helper()
	dir := shortTempDir(t, "spgv-")
	bin := filepath.Join(dir, "runsc")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	templates := filepath.Join(dir, "templates")
	if err := os.MkdirAll(filepath.Join(templates, "base", "rootfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &GVisor{Runsc: bin, DataDir: filepath.Join(dir, "data"), TemplatesDir: templates, noMount: true}
}

// `runsc create` returns while the sandbox it started keeps the inherited
// stdout and stderr open for as long as the container lives.
func TestGVisorCreateDoesNotWaitForTheContainersOutput(t *testing.T) {
	g := scriptedGVisor(t, `case "$*" in *" create "*) sleep 5 & ;; esac`)
	in := g.newInst(Spec{ID: "gvstdio"})
	if err := g.makeSockDir(in); err != nil {
		t.Fatal(err)
	}
	serveFakeAgent(t, in.sockDir)
	start := time.Now()
	if _, err := g.Create(context.Background(), Spec{ID: "gvstdio"}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Create took %s: it waited for the container to close its output", d)
	}
}

func TestGVisorCreateErrorHasRunscOutput(t *testing.T) {
	g := scriptedGVisor(t, `case "$*" in *" create "*) echo "no such platform" >&2; exit 128 ;; esac`)
	_, err := g.Create(context.Background(), Spec{ID: "gvfail"})
	if err == nil || !strings.Contains(err.Error(), "no such platform") {
		t.Fatalf("err = %v, want runsc's message", err)
	}
}

func TestConsoleKeepsOnlyTheEnd(t *testing.T) {
	var c console
	for range 100 {
		c.Write([]byte(strings.Repeat("x", 1000)))
	}
	c.Write([]byte("the end"))
	if s := c.String(); len(s) > consoleTail || !strings.HasSuffix(s, "the end") {
		t.Fatalf("len=%d, tail %q", len(s), s[len(s)-10:])
	}
}
