package main

import (
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
)

func TestCreateWithIngress(t *testing.T) {
	setupTestHome(t)
	var got *proto.CreateSandboxRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = &proto.CreateSandboxRequest{}
		json.NewDecoder(r.Body).Decode(got)
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"sb1","node_id":"n1","state":"running","ingress":{"port":8080,"socket":"/run/in/sb1.sock"}}`))
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_API_KEY", "k")
	create := func(args ...string) (string, string, error) {
		return runCLI(t, "", func() error { return cmdCreate(append([]string{"--url", srv.URL}, args...)) })
	}
	out, stderr, err := create("--ingress", "8080")
	if err != nil || out != "sb1\n" || stderr != "port 8080 is at /run/in/sb1.sock on n1\n" || got.Ingress == nil || got.Ingress.Port != 8080 {
		t.Errorf("%q %q %v, asked for %+v", out, stderr, err, got)
	}
	got = nil
	for _, port := range []string{"0", "-1", "65536"} {
		if _, _, err := create("--ingress", port); err == nil || !strings.Contains(err.Error(), "--ingress") {
			t.Errorf("--ingress %s: %v", port, err)
		}
	}
	if got != nil {
		t.Error("the server was asked")
	}
}

func TestIngressFlags(t *testing.T) {
	parse := func(args ...string) (node.IngressConfig, error) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		var c commonFlags
		addNodeFlags(fs, &c)
		err := fs.Parse(args)
		return c.ingress, err
	}
	if c, err := parse(); err != nil || c != (node.IngressConfig{}) {
		t.Errorf("without flags: %+v, %v", c, err)
	}
	want := node.IngressConfig{Dir: "/run/in", Group: "www", Mode: 0o620, MaxConns: 9}
	if c, err := parse("--ingress-dir", "/run/in", "--ingress-group", "www", "--ingress-mode", "0620", "--ingress-max-conns", "9"); err != nil || c != want {
		t.Errorf("%+v, %v", c, err)
	}
	for _, mode := range []string{"rw", "0", "0999", "7777"} {
		if _, err := parse("--ingress-mode", mode); err == nil {
			t.Errorf("mode %s was taken", mode)
		}
	}
}
