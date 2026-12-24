package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// hostileText holds what a terminal acts on: a color, a title, the 8-bit CSI,
// DEL, an override of the text's direction, and characters JSON escapes too.
const hostileText = "x\x1b[31m\x1b]0;title\x07\u009b2J\x7f\u202egnp.exe\u2066<&>\r\ny"

// checkTerminalSafe fails if out has a character that a terminal would act on.
func checkTerminalSafe(t *testing.T, what, out string) {
	t.Helper()
	for _, r := range out {
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			t.Fatalf("%s prints %U: %q", what, r, out)
		}
	}
}

// Every remote command, with a server that puts control characters in each
// field and in each error.
func TestCommandsEscapeHostileServer(t *testing.T) {
	setupTestHome(t)
	sb := map[string]any{
		"id": "sb1" + hostileText, "state": hostileText, "template": hostileText, "node_id": hostileText,
		"created_at": time.Now().UTC(), "metadata": map[string]string{hostileText: hostileText},
	}
	rules := map[string]any{
		"allow_domains": []string{hostileText}, "upgrade_https": []string{hostileText}, "intercept_tls": true,
		"credentials": []any{map[string]any{"domain": hostileText, "header": hostileText}},
	}
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out any = sb
		switch {
		case fail:
			w.WriteHeader(http.StatusConflict)
			out = map[string]string{"error": hostileText}
		case strings.HasSuffix(r.URL.Path, "/egress"):
			out = rules
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
		default:
			out = []any{sb}
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	commands := []struct {
		name string
		args []string
		run  func([]string) error
	}{
		{"ls", nil, cmdLs}, {"ls -q", []string{"-q"}, cmdLs}, {"ls --json", []string{"--json"}, cmdLs},
		{"create", nil, cmdCreate}, {"create --json", []string{"--json"}, cmdCreate},
		{"firewall get", []string{"get", "sb1"}, cmdFirewall}, {"firewall set", []string{"set", "sb1", "--allow=a.test"}, cmdFirewall},
		{"firewall get --json", []string{"get", "sb1", "--json"}, cmdFirewall},
	}
	for _, c := range commands {
		for _, refuse := range []bool{false, true} {
			t.Run(c.name, func(t *testing.T) {
				fail = refuse
				out, errOut, err := runCLI(t, "", func() error { return c.run(c.args) })
				if (err != nil) != refuse {
					t.Fatal(err)
				}
				var b bytes.Buffer
				if err != nil {
					printError(&b, err)
				}
				checkTerminalSafe(t, c.name, out+errOut+b.String())
				if refuse || !strings.HasSuffix(c.name, "--json") {
					return
				}
				var got any
				if err := json.Unmarshal([]byte(out), &got); err != nil {
					t.Fatal(err)
				}
				if list, ok := got.([]any); ok {
					got = list[0]
				}
				if strings.HasPrefix(c.name, "firewall") {
					if hosts, _ := got.(map[string]any)["allow_domains"].([]any); len(hosts) != 1 || hosts[0] != hostileText {
						t.Errorf("--json changed the allowlist: %q", hosts)
					}
					return
				}
				if id := got.(map[string]any)["id"]; id != sb["id"] {
					t.Errorf("--json changed the id: %q, want %q", id, sb["id"])
				}
			})
		}
	}
}

// Nodes send their own name, runtime and URL.
func TestAdminListsEscapeHostileValues(t *testing.T) {
	dir := t.TempDir()
	st, err := openCLIStore(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := st.UpsertNode(ctx, store.Node{ID: "n" + hostileText, State: hostileText, Runtime: hostileText, URL: "http://" + hostileText, LastHeartbeat: time.Now()}); err != nil {
		t.Fatal(err)
	}
	policy, err := json.Marshal(proto.KeyPolicy{Egress: &proto.EgressPolicy{AllowDomains: []string{hostileText}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAPIKey(ctx, store.APIKey{ID: "key_1", OwnerID: hostileText, Name: hostileText, Prefix: "sp_", Hash: "h", CreatedAt: time.Now(), SandboxID: hostileText, Policy: string(policy)}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	for name, run := range map[string]func([]string) error{"node ls": cmdNode, "key ls": cmdKey} {
		t.Run(name, func(t *testing.T) {
			out, errOut, err := runCLI(t, "", func() error { return run([]string{"ls", "--data-dir", dir}) })
			if err != nil {
				t.Fatal(err)
			}
			checkTerminalSafe(t, name, out+errOut)
			if strings.Count(out, "\n") != 2 {
				t.Errorf("want a header and one row, got %q", out)
			}
		})
	}
}

// The errors of the commands that aren't remote carry a server's text too.
func TestJoinErrorEscapesGateway(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, hostileText)
	}))
	defer srv.Close()
	home := t.TempDir()
	args, _ := json.Marshal([]string{"join", srv.URL, "--runtime=local", "--data-dir", filepath.Join(home, "data")})
	c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUsageHelper$")
	c.Env = append(os.Environ(), "SAFEPIT_TEST_USAGE_ARGS="+string(args), "HOME="+home, "XDG_CONFIG_HOME="+home, "SAFEPIT_JOIN_TOKEN=t")
	out, err := c.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "sp: ") {
		t.Fatalf("join worked against a server that refuses it: %v %q", err, out)
	}
	checkTerminalSafe(t, "join", string(out))
}

func FuzzEscaping(f *testing.F) {
	for _, s := range []string{"", "plain", hostileText, "\xff\xfe", "\\x1b", "\u2028\u2029", "é😀", "a\x00b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		cell := sanitizeCell(s)
		checkTerminalSafe(t, "sanitizeCell", cell)
		if strings.Contains(cell, "\n") {
			t.Fatalf("a cell of more lines: %q", cell)
		}
		if sanitizeCell(cell) != cell {
			t.Fatalf("not stable: %q", cell)
		}
		var b bytes.Buffer
		if err := writeJSON(&b, []any{s, map[string]string{s: s}}); err != nil {
			t.Fatal(err)
		}
		checkTerminalSafe(t, "writeJSON", b.String())
		var got []any
		if err := json.Unmarshal(b.Bytes(), &got); err != nil {
			t.Fatalf("%v in %q", err, b.String())
		}
		if !utf8.ValidString(s) {
			return // encoding/json replaces each bad byte
		}
		if got[0] != s || got[1].(map[string]any)[s] != s {
			t.Fatalf("read back %q, want %q", got, s)
		}
	})
}
