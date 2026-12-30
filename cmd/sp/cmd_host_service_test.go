package main

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// The command changes the store beside a running server, and a sandbox gets the
// service by its name.
func TestHostServiceCommand(t *testing.T) {
	dir := t.TempDir()
	a, err := app.Start(context.Background(), app.Config{Role: "all", Runtime: "local", Domain: "safepit-cli.test", DataDir: dir, Store: "sqlite",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	run := func(args ...string) (string, error) {
		t.Helper()
		out, _, err := runCLI(t, "", func() error { return cmdHostService(append(args, "--data-dir="+dir)) })
		return out, err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("sp host-service %v: %v", args, err)
		}
		return out
	}
	for _, bad := range [][]string{{"set", "db"}, {"set", "db", "--socket=/run/db.sock"}, {"set", "db", "--socket=db.sock", "--owners=*"},
		{"set", "DB", "--socket=/run/db.sock", "--owners=*"}, {"rm"}, {"rm", "db"}, {"what"}} {
		if _, err := run(bad...); err == nil {
			t.Errorf("%v: no error", bad)
		}
	}
	must("set", "db", "--socket=/run/db.sock", "--owners=team-a,dev", "--max-connections=12", "--max-connections-per-owner=4")
	must("set", "off", "--socket=/run/off.sock", "--owners=none")
	if out := must("ls"); !strings.Contains(out, "dev,team-a") || !strings.Contains(out, "/run/off.sock") || !strings.Contains(strings.Join(strings.Fields(out), " "), "/run/db.sock 12 4 dev") {
		t.Errorf("%s", out)
	}
	t.Setenv("SAFEPIT_API_KEY", a.APIKey)
	create := func(service string) (string, error) {
		out, _, err := runCLI(t, "", func() error { return cmdCreate([]string{"--url=" + a.URL, "--service=" + service}) })
		return strings.TrimSpace(out), err
	}
	id, err := create("db=/run/db.sock")
	if err != nil {
		t.Fatal(err)
	}
	c, err := cliNewClient(a.URL, a.APIKey)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := c.GetSandbox(t.Context(), id)
	if err != nil || !reflect.DeepEqual(sb.Services, []proto.SandboxService{{Name: "db", Path: "/run/db.sock"}}) {
		t.Errorf("%+v, %v", sb.Services, err)
	}
	if _, err := create("off=/run/db.sock"); err == nil || !strings.Contains(err.Error(), "off") {
		t.Errorf("a service of nobody: %v", err)
	}
	must("rm", "db")
	if out := must("ls"); strings.Contains(out, "/run/db.sock") {
		t.Errorf("%s", out)
	}
}

func TestParseService(t *testing.T) {
	for in, want := range map[string]proto.SandboxService{
		"mysql=/run/mysql.sock":      {Name: "mysql", Path: "/run/mysql.sock"},
		"mysql=/run/mysql.sock:3306": {Name: "mysql", Path: "/run/mysql.sock", TCPPort: 3306},
	} {
		if got, err := parseService(in); err != nil || got != want {
			t.Errorf("%s: %+v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "mysql", "mysql=", "=/run/a", "mysql=/run/a:", "mysql=/run/a:x", "mysql=/run/a:0", "mysql=/run/a:70000", "mysql=run/a"} {
		if got, err := parseService(bad); err == nil {
			t.Errorf("%q: %+v", bad, got)
		}
	}
}
