package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/doctor"
	"github.com/Danutu89/safepit/internal/store"
)

// The commands of the operator, on the store of a server that doesn't run.

func admin(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runCLI(t, "", func() error {
		switch args[0] {
		case "token":
			return cmdToken(args[1:])
		case "node":
			return cmdNode(args[1:])
		case "snapshots":
			return cmdSnapshots(args[1:])
		}
		return fmt.Errorf("no %s here", args[0])
	})
}

// rows are the lines of a table without its header, in cells.
func rows(out string) (all [][]string) {
	for i, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if i > 0 {
			all = append(all, regexp.MustCompile(` {2,}`).Split(strings.TrimSpace(line), -1))
		}
	}
	return all
}

func withStore(t *testing.T, dir string, use func(st store.Store)) {
	t.Helper()
	st, err := openCLIStore(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	use(st)
}

func TestTokenCommand(t *testing.T) {
	dir := t.TempDir()
	begin := time.Now().UTC().Truncate(time.Second)
	out, _, err := admin(t, "token", "create", "--data-dir="+dir, "--ttl=2h", "--max-uses=3")
	if err != nil {
		t.Fatal(err)
	}
	token, id := field(t, out, "token"), field(t, out, "id")
	expires, err := time.Parse(time.RFC3339, field(t, out, "expires"))
	if err != nil || expires.Before(begin.Add(2*time.Hour)) || expires.After(time.Now().Add(2*time.Hour)) || field(t, out, "max_uses") != "3" {
		t.Errorf("create: expires %v (%v), max_uses %s", expires, err, field(t, out, "max_uses"))
	}
	out, _, err = admin(t, "token", "create", "--data-dir="+dir, "--ttl=0")
	if err != nil || field(t, out, "expires") != "never" || field(t, out, "max_uses") != "unlimited" {
		t.Errorf("a token for ever: %v\n%s", err, regexp.MustCompile(`token: .*`).ReplaceAllString(out, "token: …"))
	}
	forever := field(t, out, "id")
	out, _, err = admin(t, "token", "create", "--data-dir="+dir, "--owner=acme")
	if err != nil {
		t.Fatal(err)
	}
	owned := field(t, out, "id")
	if _, _, err := admin(t, "token", "create", "--data-dir="+dir, "--owner=not an id"); err == nil {
		t.Error("a token for an owner who can't be")
	}

	// What was printed is what lets a node in.
	withStore(t, dir, func(st store.Store) {
		l, err := st.(store.JoinTokenStore).ListJoinTokens(context.Background())
		if err != nil || len(l) != 3 {
			t.Fatalf("%d tokens, %v", len(l), err)
		}
		i := slices.IndexFunc(l, func(j store.JoinToken) bool { return j.ID == id })
		if i < 0 || l[i].TokenHash != store.HashKey(token) || l[i].MaxUses != 3 {
			t.Errorf("the token kept is not the one printed")
		}
	})

	if out, _, err = admin(t, "token", "revoke", id, "--data-dir="+dir); err != nil || out != "revoked join token "+id+"\n" {
		t.Errorf("revoke: %q, %v", out, err)
	}
	out, _, err = admin(t, "token", "ls", "--data-dir="+dir)
	if err != nil || strings.Contains(out, token) || strings.Contains(out, store.HashKey(token)) {
		t.Fatalf("ls: %v, or it shows a token", err)
	}
	seen := map[string][]string{}
	for _, r := range rows(out) {
		seen[r[0]] = r
	}
	if r := seen[id]; len(r) != 7 || r[6] != "-" || r[2] != expires.Format(time.RFC3339) || r[3] != "0" || r[4] != "3" || r[5] == "-" {
		t.Errorf("the revoked one: %q", r)
	}
	if r := seen[owned]; len(r) != 7 || r[6] != "acme" {
		t.Errorf("that of an owner: %q", r)
	}
	if r := seen[forever]; len(r) != 7 || r[2] != "never" || r[4] != "unlimited" || r[5] != "-" {
		t.Errorf("the other one: %q", r)
	}
}

func TestAdminCommandErrors(t *testing.T) {
	dir := "--data-dir=" + t.TempDir()
	t.Setenv("SAFEPIT_DATABASE_URL", "")
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"token":                  {[]string{"token"}, "usage: sp token create"},
		"token word":             {[]string{"token", "make"}, `unknown token command "make"`},
		"token ttl":              {[]string{"token", "create", dir, "--ttl=-1s"}, "--ttl must be >= 0"},
		"token uses":             {[]string{"token", "create", dir, "--max-uses=-1"}, "--max-uses must be >= 0"},
		"token revoke":           {[]string{"token", "revoke", dir}, "usage: sp token revoke"},
		"token revoke extra":     {[]string{"token", "revoke", "a", "b", dir}, `unexpected argument "b"`},
		"token revoke unknown":   {[]string{"token", "revoke", "jt_nope", dir}, "not found"},
		"token postgres":         {[]string{"token", "ls", "--store=postgres"}, "SAFEPIT_DATABASE_URL"},
		"token create store":     {[]string{"token", "create", "--store=none:x"}, "none"},
		"token revoke store":     {[]string{"token", "revoke", "a", "--store=none:x"}, "none"},
		"node":                   {[]string{"node"}, "usage: sp node ls"},
		"node word":              {[]string{"node", "empty"}, `unknown node command "empty"`},
		"node ls store":          {[]string{"node", "ls", "--store=none:x"}, "none"},
		"node rotate":            {[]string{"node", "rotate", dir}, "usage: sp node rotate <id>"},
		"node rotate unknown":    {[]string{"node", "rotate", "n9", dir}, "not found"},
		"node rotate store":      {[]string{"node", "rotate", "n9", "--store=none:x"}, "none"},
		"node revoke":            {[]string{"node", "revoke", dir}, "usage: sp node revoke <id>"},
		"node revoke extra":      {[]string{"node", "revoke", "a", "b", dir}, `unexpected argument "b"`},
		"node revoke unknown":    {[]string{"node", "revoke", "n9", dir}, "not found"},
		"node revoke store":      {[]string{"node", "revoke", "n9", "--store=none:x"}, "none"},
		"node stop extra":        {[]string{"node", "stop-sandboxes", "n1", dir}, `unexpected argument "n1"`},
		"snapshots":              {[]string{"snapshots"}, "usage: sp snapshots prune-images"},
		"snapshots word":         {[]string{"snapshots", "prune"}, `unknown snapshots command "prune"`},
		"snapshots extra":        {[]string{"snapshots", "prune-images", "x"}, `unexpected argument "x"`},
		"snapshots on a disk":    {[]string{"snapshots", "prune-images", "--snapshots=/var/lib/x"}, "want the s3:// URL"},
		"snapshots of no bucket": {[]string{"snapshots", "prune-images", "--snapshots=s3://"}, "bucket"},
	} {
		if out, _, err := admin(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
			t.Errorf("%s: %v (output %q), want %q", name, err, out, tc.want)
		}
	}
	for _, name := range []string{"token", "node", "snapshots"} {
		if out, usage, err := admin(t, name, "--help"); err != nil || out != "" || !strings.HasPrefix(usage, "usage: sp "+name+" ") {
			t.Errorf("%s --help: %q %q %v", name, out, usage, err)
		}
	}
}

// Each spelling of --store opens the store that it names.
func TestOpenCLIStore(t *testing.T) {
	dir := t.TempDir()
	add := func(dataDir, dsn, id string) {
		t.Helper()
		st, err := openCLIStore(dataDir, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.UpsertNode(context.Background(), store.Node{ID: id, State: "online"}); err != nil {
			t.Fatal(err)
		}
	}
	add(dir, "sqlite", "n1")
	add("elsewhere", "sqlite:"+filepath.Join(dir, "safepit.db"), "n2")
	add(dir, "", "n3")
	out, _, err := admin(t, "node", "ls", "--data-dir="+dir)
	var ids []string
	for _, r := range rows(out) {
		ids = append(ids, r[0])
	}
	if slices.Sort(ids); err != nil || !slices.Equal(ids, []string{"n1", "n2", "n3"}) {
		t.Errorf("nodes %q, %v", ids, err)
	}
	t.Setenv("SAFEPIT_DATABASE_URL", "postgres://u:pw@127.0.0.1:1/x?connect_timeout=5")
	if st, err := openCLIStore(dir, "postgres"); err == nil {
		st.Close()
		t.Error("opened a Postgres that is not there")
	} else if strings.Contains(err.Error(), "pw") {
		t.Errorf("the password is in %v", err)
	}
}

func TestNodeCommand(t *testing.T) {
	dir := t.TempDir()
	seen := time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC)
	withStore(t, dir, func(st store.Store) {
		for _, n := range []store.Node{
			{ID: "near", State: "online", Runtime: "gvisor", URL: "http://10.0.0.2:8080", LastHeartbeat: seen, TokenHash: "h1", TokenEnc: "e1", TokenIssuedAt: time.Now().Add(-48 * time.Hour)},
			{ID: "far\x1b[31m", State: "offline", Runtime: "firecracker", LastHeartbeat: seen, TokenHash: "h2", PendingTokenHash: "h3"},
		} {
			if err := st.UpsertNode(context.Background(), n); err != nil {
				t.Fatal(err)
			}
		}
	})
	list := func() map[string][]string {
		t.Helper()
		out, _, err := admin(t, "node", "ls", "--data-dir="+dir)
		if err != nil || strings.Contains(out, "\x1b") {
			t.Fatalf("ls: %v\n%q", err, out)
		}
		m := map[string][]string{}
		for _, r := range rows(out) {
			if len(r) != 15 {
				t.Fatalf("row %q", r)
			}
			m[r[0][:3]] = r
		}
		return m
	}
	l := list()
	if r := l["nea"]; r[1] != "online" || r[2] != "gvisor" || r[3] != "direct" || r[4] != "http://10.0.0.2:8080" || r[5] != "2026-05-04T03:02:01Z" || !strings.HasPrefix(r[6], "48h0m") || r[7] != "no" || r[8] != "no" || r[9] != "no" {
		t.Errorf("near: %q", r)
	}
	if r := l["far"]; r[1] != "offline" || r[3] != "tunnel" || r[4] != "-" || r[7] != "yes" {
		t.Errorf("far: %q", r)
	}

	if out, _, err := admin(t, "node", "rotate", "near", "--data-dir="+dir); err != nil || !strings.Contains(out, "rotation requested for node near") {
		t.Errorf("rotate: %q, %v", out, err)
	}
	if r := list()["nea"]; r[8] != "yes" {
		t.Errorf("after rotate: %q", r)
	}
	if out, _, err := admin(t, "node", "revoke", "--data-dir="+dir, "near"); err != nil || out != "revoked node token for near\n" {
		t.Errorf("revoke: %q, %v", out, err)
	}
	withStore(t, dir, func(st store.Store) {
		n, err := st.GetNode(context.Background(), "near")
		if err != nil || n.TokenHash != "" || n.TokenEnc != "" || n.State == "online" {
			t.Errorf("after revoke the node has a token (%v) and is %q, %v", n.TokenHash != "", n.State, err)
		}
		if n, err := st.GetNode(context.Background(), "far\x1b[31m"); err != nil || n.TokenHash != "h2" {
			t.Errorf("the other node lost its token: %v", err)
		}
	})
}

func TestNodeStopSandboxes(t *testing.T) {
	dir := t.TempDir()
	out, _, err := admin(t, "node", "stop-sandboxes", "--data-dir="+dir)
	if err != nil || out != "stopped 0 sandbox(es) left running in "+dir+"\n" {
		t.Errorf("a directory without microVMs: %q, %v", out, err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("it made %v", left)
	}
}

// bucket is the part of S3 that prune-images needs.
type bucket struct {
	mu      sync.Mutex
	objects map[string]int64
	used    map[string]time.Time
	deleted []string
	broken  bool
}

func (b *bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key, _ := strings.CutPrefix(r.URL.Path, "/images/")
	switch {
	case b.broken || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKTEST/"):
		http.Error(w, "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden)
	case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
		type content struct {
			Key, LastModified string
			Size              int64
		}
		out := struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []content
		}{}
		for k, size := range b.objects {
			out.Contents = append(out.Contents, content{Key: k, Size: size, LastModified: b.used[k].UTC().Format(time.RFC3339)})
		}
		_ = xml.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPut:
		n, _ := io.Copy(io.Discard, r.Body)
		b.objects[key], b.used[key] = n, time.Now()
	case r.Method == http.MethodDelete:
		delete(b.objects, key)
		b.deleted = append(b.deleted, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
	}
}

func TestPruneImages(t *testing.T) {
	old, recent := strings.Repeat("a", 64), strings.Repeat("b", 64)
	b := &bucket{objects: map[string]int64{}, used: map[string]time.Time{}}
	put := func(key string, size int64, age time.Duration) {
		b.objects[key], b.used[key] = size, time.Now().Add(-age)
	}
	put("snap/bases/"+old+"/blocks/"+strings.Repeat("c", 64), 3<<20, 30*24*time.Hour)
	put("snap/bases/"+recent+"/blocks/"+strings.Repeat("d", 64), 1<<20, 48*time.Hour)
	srv := httptest.NewServer(b)
	defer srv.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "AKTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_SESSION_TOKEN", "")
	prune := func(args ...string) (string, error) {
		out, _, err := admin(t, append([]string{"snapshots", "prune-images", "--snapshots=s3://images/snap?endpoint=" + srv.URL + "&region=us-east-1"}, args...)...)
		return out, err
	}

	if _, err := prune("--older-than=1h"); err == nil || !strings.Contains(err.Error(), "too short") {
		t.Errorf("an age under a day: %v", err)
	}
	out, err := prune()
	if err != nil {
		t.Fatal(err)
	}
	r := rows(out)
	if len(r) != 3 || r[0][0] != old[:12] || r[0][1] != "3.0 MiB" || r[0][3] != "unused" || r[1][0] != recent[:12] || r[1][3] != "recent" ||
		!strings.HasSuffix(out, "1 unused image(s), 3.0 MiB; delete them with --delete\n") {
		t.Errorf("list:\n%s", out)
	}
	if len(b.deleted) != 0 || len(b.objects) != 2 {
		t.Fatalf("listing deleted %v", b.deleted)
	}

	out, err = prune("--delete")
	if err != nil || !strings.HasSuffix(out, "deleted 1 image(s), 3.0 MiB\n") || rows(out)[0][3] != "deleted" {
		t.Errorf("delete: %v\n%s", err, out)
	}
	if len(b.objects) != 1 || b.objects["snap/bases/"+recent+"/blocks/"+strings.Repeat("d", 64)] == 0 {
		t.Errorf("left: %v", b.objects)
	}
	if out, err = prune(); err != nil || !strings.HasSuffix(out, "no unused images\n") {
		t.Errorf("afterwards: %v\n%s", err, out)
	}
	b.broken = true
	if out, err = prune(); err == nil || out != "" || strings.Contains(err.Error(), "secret") {
		t.Errorf("a store that refuses: %q, %v", out, err)
	}
}

func TestDoctorReport(t *testing.T) {
	var out strings.Builder
	printDoctorReport(&out, doctor.Report{Requested: "auto", Selected: "gvisor", Usable: true, Checks: []doctor.Check{
		{Name: "kvm", Status: doctor.StatusWarn, Detail: "missing", Fix: "enable it"}, {Name: "runsc", Status: doctor.StatusOK, Detail: "found"}}})
	for _, want := range []string{"requested=auto selected=gvisor  (production runtime ready)\n", "missing\n", "fix: enable it\n", "result: OK - runtime \"gvisor\" is usable\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
	if strings.Count(out.String(), "fix:") != 1 {
		t.Errorf("a fix for what is right:\n%s", out.String())
	}
}

// Scripts read the exit code: 0 for a host that can run a server, 1 for one
// that can't, 2 for a mistake.
func TestDoctorCommand(t *testing.T) {
	dir := t.TempDir()
	code, out, errOut := spProcess(t, nil, "doctor", "--runtime=firecracker", "--data-dir="+filepath.Join(dir, "none"))
	if code != 1 || !strings.Contains(out, "requested=firecracker") || !strings.Contains(out, "result: NOT USABLE") || !strings.Contains(out, "does not exist") {
		t.Errorf("exit %d\n%s%s", code, out, errOut)
	}
	code, out, errOut = spProcess(t, nil, "doctor", "--json", "--runtime=local", "--data-dir="+dir)
	if code != 1 || !strings.Contains(out, `"requested": "local"`) || !strings.HasPrefix(out, "{") {
		t.Errorf("--json: exit %d\n%s%s", code, out, errOut)
	}
	for want, args := range map[string][]string{
		`unexpected argument "now"`: {"doctor", "now"},
		`unknown runtime "docker"`:  {"doctor", "--runtime=docker"},
		"--fast":                    {"doctor", "--fast"},
	} {
		if code, out, errOut := spProcess(t, nil, args...); code != 2 || out != "" || !strings.Contains(errOut, want) {
			t.Errorf("%q: exit %d, %q %q", args, code, out, errOut)
		}
	}
	if code, _, errOut := spProcess(t, nil, "doctor", "--help"); code != 0 || !strings.Contains(errOut, "usage: sp doctor") {
		t.Errorf("--help: exit %d, %q", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "none")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("doctor made the data directory: %v", err)
	}
}

// A store in memory would be gone with the command, and what it made with it.
func TestAdminOfAStoreInMemory(t *testing.T) {
	for _, args := range [][]string{{"token", "create"}, {"token", "ls"}, {"node", "ls"}} {
		out, _, err := admin(t, append(args, "--store=memory", "--data-dir="+t.TempDir())...)
		if err == nil || !strings.Contains(err.Error(), "only exists inside the server") || out != "" {
			t.Errorf("%v: %q, %v", args, out, err)
		}
	}
}
