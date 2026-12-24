package e2e

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

func (a *api) openPTY(id string, req proto.PTYStartRequest) (*client.PTY, error) {
	a.t.Helper()
	c, err := client.New(client.Config{BaseURL: a.base, APIKey: a.key, HTTPClient: a.hc})
	if err != nil {
		a.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	a.t.Cleanup(cancel)
	return c.OpenPTY(ctx, id, req)
}

// ptyRoundTrip types into a program on a real terminal, resizes it and gets its
// exit code, through whatever is between a and the sandbox.
func ptyRoundTrip(t *testing.T, a *api, id string) {
	t.Helper()
	p, err := a.openPTY(id, proto.PTYStartRequest{
		Shell: `test -t 0 && test -t 1 && stty -echo && echo ready; read x; echo "got $x"; stty size; exit 7`, Rows: 24, Cols: 80})
	if err != nil {
		t.Fatalf("open pty: %v", err)
	}
	var out bytes.Buffer
	typed := false
	code, err := p.Run(func(b []byte) error {
		out.Write(b)
		if !typed && strings.Contains(out.String(), "ready") {
			typed = true
			if err := p.Resize(41, 132); err != nil {
				return err
			}
			_, err := p.Write([]byte("hello\r"))
			return err
		}
		return nil
	})
	if err != nil || code != 7 || !strings.Contains(out.String(), "got hello") || !strings.Contains(out.String(), "41 132") {
		t.Fatalf("pty: exit=%d err=%v out=%q", code, err, out.String())
	}
}

func TestPTYDirectNode(t *testing.T) {
	env := startHA(t, haOpts{directNode: true})
	ptyRoundTrip(t, env.apiA, createSandbox(t, env.apiA))
}

func TestPTYTunnelAndRelay(t *testing.T) {
	env := startHA(t, haOpts{})
	id := createSandbox(t, env.apiA)
	ptyRoundTrip(t, env.apiA, id) // through the node's tunnel
	ptyRoundTrip(t, env.apiB, id) // and through the other replica first
}

func TestPTYWakesSandbox(t *testing.T) {
	_, c := start(t, app.Config{IdleTimeout: 150 * time.Millisecond, HibernateAfter: 150 * time.Millisecond, TickInterval: 25 * time.Millisecond})
	id := createSandbox(t, c)
	waitState(t, c, id, proto.StateHibernated, 5*time.Second)
	ptyRoundTrip(t, c, id)

	// An open terminal keeps the sandbox awake; a client that leaves does not.
	p, err := c.openPTY(id, proto.PTYStartRequest{Cmd: []string{"cat"}})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	var st proto.Sandbox
	if c.do("GET", "/v1/sandboxes/"+id, nil, &st); st.State != proto.StateRunning {
		t.Fatalf("with an open terminal: %s", st.State)
	}
	p.Close()
	waitState(t, c, id, proto.StateHibernated, 5*time.Second)
}

func TestPTYRefusals(t *testing.T) {
	a, c := start(t, app.Config{})
	id := createSandbox(t, c)
	status := func(err error) int {
		var e *client.APIError
		if errors.As(err, &e) {
			return e.StatusCode
		}
		return 0
	}
	other := *c
	var err error
	if other.key, err = a.Gateway.CreateAPIKey(context.Background(), "someone-else", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.openPTY(id, proto.PTYStartRequest{}); status(err) != http.StatusNotFound {
		t.Errorf("another owner: %v", err)
	}
	var tok struct {
		Token string `json:"token"`
	}
	if code := c.do("POST", "/v1/sandboxes/"+id+"/mcp-token", map[string]any{}, &tok); code/100 != 2 || tok.Token == "" {
		t.Fatalf("mcp token: %d", code)
	}
	bound := *c
	bound.key = tok.Token
	if _, err := bound.openPTY(id, proto.PTYStartRequest{}); status(err) != http.StatusForbidden {
		t.Errorf("a token of the sandbox's MCP endpoint: %v", err)
	}
	if code := c.do("GET", "/v1/sandboxes/"+id+"/pty", nil, nil); code != http.StatusUpgradeRequired {
		t.Errorf("a plain GET: %d", code)
	}
	p, err := c.openPTY(id, proto.PTYStartRequest{Cmd: []string{"/no/such/program"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Run(func([]byte) error { return nil }); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Errorf("a missing program: %v", err)
	}
}
