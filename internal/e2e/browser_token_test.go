package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/ws"
)

const browserPage = "https://app.example.com"

// lockedLog is a log that several write to.
type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// adminAt is the admin API of a, with a new token.
func adminAt(t *testing.T, a *app.App, hc *http.Client) *api {
	t.Helper()
	token, prefix := gateway.NewAdminToken()
	if err := a.Store.CreateAdminToken(t.Context(), store.AdminToken{ID: gateway.NewAdminID(), Hash: store.HashKey(token), Prefix: prefix, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return &api{t: t, base: a.AdminURL, key: token, hc: hc}
}

// terminal does what new WebSocket(url, ["safepit.terminal", token]) does in a page.
func (a *api) terminal(id, origin, token string) (*ws.Conn, error) {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	a.t.Cleanup(cancel)
	h := http.Header{"Sec-WebSocket-Protocol": {proto.BrowserTerminalProtocol + ", " + token}}
	if origin != "" {
		h.Set("Origin", origin)
	}
	return ws.Dial(ctx, protocolCheck{a}, a.base+"/v1/sandboxes/"+id+"/pty", h, 2*ptywire.MaxData)
}

// protocolCheck fails as a browser does when the answer names no subprotocol that
// was asked for.
type protocolCheck struct{ a *api }

func (p protocolCheck) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := p.a.hc.Transport.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusSwitchingProtocols && resp.Header.Get("Sec-WebSocket-Protocol") != proto.BrowserTerminalProtocol {
		resp.Body.Close()
		return nil, errors.New("the subprotocol is " + resp.Header.Get("Sec-WebSocket-Protocol"))
	}
	return resp, err
}

func refusedWith(err error) int {
	var se *ws.StatusError
	if !errors.As(err, &se) {
		return 0
	}
	se.Response.Body.Close()
	return se.Response.StatusCode
}

// typed starts a shell command on c and returns once it printed want.
func typed(t *testing.T, c *ws.Conn, shell, want string) {
	t.Helper()
	b, _ := json.Marshal(proto.PTYStartRequest{Shell: shell, Rows: 24, Cols: 80})
	if err := c.WriteText(b); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for !strings.Contains(out.String(), want) {
		b, _, err := c.Read()
		if err != nil {
			t.Fatalf("%v after %q", err, out.String())
		}
		f, err := ptywire.Parse(b)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(f.Data)
	}
}

// ending is how c is closed; it reads until then.
func ending(c *ws.Conn) chan *ws.CloseError {
	end := make(chan *ws.CloseError, 1)
	go func() {
		for {
			if _, _, err := c.Read(); err != nil {
				var bye *ws.CloseError
				errors.As(err, &bye)
				end <- bye
				return
			}
		}
	}()
	return end
}

// A page of another origin opens a terminal and files at the gateways itself, with
// tokens that the service asked the other replica for.
func TestBrowserTokens(t *testing.T) {
	log := &lockedLog{}
	h := startHA(t, haOpts{origins: browserPage, logger: slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	admin := adminAt(t, h.a, h.apiA.hc)
	id, id2 := createSandbox(t, h.apiA), createSandbox(t, h.apiA)
	var tokens []string
	mint := func(person, action, path string) proto.BrowserToken {
		t.Helper()
		var b proto.BrowserToken
		if code := admin.do("POST", "/admin/v1/owners/o1/browser-tokens", proto.BrowserTokenRequest{SandboxID: id, Person: person, Action: action, Path: path}, &b); code != http.StatusCreated {
			t.Fatalf("no token: %d", code)
		}
		tokens = append(tokens, b.Token)
		return b
	}
	terminal := func(a *api, person string) *ws.Conn {
		t.Helper()
		c, err := a.terminal(id, browserPage, mint(person, proto.BrowserTerminal, "").Token)
		if err != nil {
			t.Fatalf("terminal of %s: %v", person, err)
		}
		return c
	}

	// A file, written through B and read through A.
	fetch := func(a *api, method, to, origin, token, body string) (int, http.Header, string) {
		t.Helper()
		u, err := url.Parse(to)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(method, a.base+u.RequestURI(), strings.NewReader(body))
		req.Header.Set("Origin", origin)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := a.hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, string(b)
	}
	put := mint("ann", proto.BrowserWriteFile, "/dir/a b.txt")
	if code, head, body := fetch(h.apiB, "PUT", put.URL, browserPage, put.Token, "from the page"); code != 200 || head.Get("Access-Control-Allow-Origin") != browserPage {
		t.Fatalf("write: %d %v %s", code, head, body)
	}
	get := mint("ann", proto.BrowserReadFile, "/dir/a b.txt")
	if code, _, _ := fetch(h.apiA, "GET", get.URL, "https://evil.example.com", get.Token, ""); code != http.StatusForbidden {
		t.Fatalf("a file for another origin: %d", code)
	}
	if code, head, body := fetch(h.apiA, "GET", get.URL, browserPage, get.Token, ""); code != 200 || body != "from the page" || head.Get("Access-Control-Allow-Origin") != browserPage {
		t.Fatalf("read: %d %v %s", code, head, body)
	}
	for _, a := range []*api{h.apiA, h.apiB} {
		if code, _, _ := fetch(a, "GET", get.URL, browserPage, get.Token, ""); code != http.StatusUnauthorized {
			t.Fatalf("read again: %d", code)
		}
	}

	// What a token for a terminal doesn't open.
	if _, err := h.apiB.terminal(id2, browserPage, mint("ann", proto.BrowserTerminal, "").Token); refusedWith(err) != http.StatusUnauthorized {
		t.Errorf("a token for one sandbox opens another: %v", err)
	}
	if code, _, _ := fetch(h.apiB, "GET", get.URL, browserPage, mint("ann", proto.BrowserTerminal, "").Token, ""); code != http.StatusUnauthorized {
		t.Errorf("a token for a terminal opens a file: %d", code)
	}
	if _, err := h.apiB.terminal(id, browserPage, mint("ann", proto.BrowserReadFile, "/x").Token); refusedWith(err) != http.StatusUnauthorized {
		t.Errorf("a token for a file opens a terminal: %v", err)
	}
	once := mint("ann", proto.BrowserTerminal, "").Token
	for _, origin := range []string{"", "https://evil.example.com"} {
		if _, err := h.apiB.terminal(id, origin, once); refusedWith(err) != http.StatusForbidden {
			t.Errorf("a terminal for origin %q: %v", origin, err)
		}
	}
	first, err := h.apiB.terminal(id, browserPage, once)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []*api{h.apiA, h.apiB} { // while the first is open
		if _, err := a.terminal(id, browserPage, once); refusedWith(err) != http.StatusUnauthorized {
			t.Errorf("a second terminal with one token: %v", err)
		}
	}
	typed(t, first, "echo open; read x", "open")
	first.Close(ws.CloseNormal, "")
	if _, err := h.apiA.terminal(id, browserPage, once); refusedWith(err) != http.StatusUnauthorized {
		t.Errorf("after the first is closed: %v", err)
	}

	// Ann is out of the workspace. Replica A hears of it, one of the terminals is on B.
	annA, annB, bob := terminal(h.apiA, "ann"), terminal(h.apiB, "ann"), terminal(h.apiB, "bob")
	typed(t, annA, "echo open; read x", "open")
	typed(t, annB, "echo open; read x", "open")
	typed(t, bob, "echo open; read x; echo got $x; read y", "open")
	unused := mint("ann", proto.BrowserTerminal, "").Token
	endA, endB := ending(annA), ending(annB)
	if code := admin.do("DELETE", "/admin/v1/owners/o1/people/ann/browser-tokens", nil, nil); code != http.StatusNoContent {
		t.Fatal(code)
	}
	for name, end := range map[string]chan *ws.CloseError{"A": endA, "B": endB} {
		select {
		case bye := <-end:
			if bye == nil || bye.Code != ws.ClosePolicy || !strings.Contains(bye.Reason, "taken back") {
				t.Errorf("the terminal on %s closed with %v", name, bye)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("the terminal on %s goes on", name)
		}
	}
	if _, err := h.apiB.terminal(id, browserPage, unused); refusedWith(err) != http.StatusUnauthorized {
		t.Errorf("a token from before opens one after: %v", err)
	}
	if err := bob.Write(ptywire.Append(nil, ptywire.Frame{Type: ptywire.Stdin, Data: []byte("still here\r")})); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for !strings.Contains(out.String(), "got still here") {
		b, _, err := bob.Read()
		if err != nil {
			t.Fatalf("the terminal of somebody else: %v", err)
		}
		out.Write(b)
	}

	// The suspension of the owner closes them as it does the others.
	endBob := ending(bob)
	if code := admin.do("PUT", "/admin/v1/owners/o1/suspension", proto.SuspendRequest{Reason: "unpaid"}, nil); code != 200 {
		t.Fatal(code)
	}
	select {
	case <-endBob:
	case <-time.After(15 * time.Second):
		t.Fatal("the terminal of a suspended owner goes on")
	}
	said := log.String()
	if !strings.Contains(said, "browser-tokens") {
		t.Fatal("the log is empty: this proves nothing")
	}
	for _, token := range tokens {
		if strings.Contains(said, strings.TrimPrefix(token, proto.BrowserTokenPrefix)) {
			t.Fatal("the log has a token")
		}
	}
}
