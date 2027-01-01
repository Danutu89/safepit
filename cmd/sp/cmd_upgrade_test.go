package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

var upgradeAsset = "safepit-" + runtime.GOOS + "-" + runtime.GOARCH

// fakeSP is a program that answers `version` as sp does.
func fakeSP(v string) string { return "#!/bin/sh\necho safepit " + v + "\n" }

func sumsOf(files map[string]string) string {
	var b strings.Builder
	for name, body := range files {
		fmt.Fprintf(&b, "%x  %s\n", sha256.Sum256([]byte(body)), name)
	}
	return b.String()
}

type fakeRelease map[string]string

func release(tag string) fakeRelease {
	files := fakeRelease{upgradeAsset: fakeSP(strings.TrimPrefix(tag, "v")), "safepit-plan9-mips": "no"}
	files["SHA256SUMS"] = sumsOf(files)
	return files
}

// fakeGitHub answers like the release pages of a GitHub repository: the files
// are on another host, storage.
type fakeGitHub struct {
	releases map[string]fakeRelease // by tag
	latest   string                 // the tag /releases/latest leads to; "" is no final release
	storage  string
	// file, if set, answers for the files instead.
	file  func(w http.ResponseWriter, r *http.Request, name string)
	asked []string // paths
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
		http.Error(w, "credentials", http.StatusBadRequest)
		return
	}
	g.asked = append(g.asked, strings.TrimPrefix(r.URL.Path, "/o/r"))
	path, ok := strings.CutPrefix(r.URL.Path, "/o/r/releases/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if path == "latest" {
		to := "/o/r/releases"
		if g.latest != "" {
			to += "/tag/" + g.latest
		}
		http.Redirect(w, r, to, http.StatusFound)
		return
	}
	tag, name, _ := strings.Cut(strings.TrimPrefix(path, "download/"), "/")
	if _, ok := g.releases[tag][name]; !ok {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, g.storage+"/"+tag+"/"+name+"?signature=hush", http.StatusFound)
}

func (g *fakeGitHub) serveFile(w http.ResponseWriter, r *http.Request) {
	tag, name, _ := strings.Cut(r.URL.Path[1:], "/")
	if g.file != nil {
		g.file(w, r, name)
		return
	}
	w.Write([]byte(g.releases[tag][name]))
}

// binaries counts the requests for the program itself.
func (g *fakeGitHub) binaries() (n int) {
	for _, p := range g.asked {
		if strings.HasSuffix(p, "/"+upgradeAsset) {
			n++
		}
	}
	return n
}

func replace[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// installed is an sp of version v, run through a symlink.
type installed struct{ exe, link string }

func installSP(t *testing.T, v string) installed {
	t.Helper()
	t.Setenv("SAFEPIT_DOWNLOAD_URL", "")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	in := installed{exe: filepath.Join(root, "app", "sp"), link: filepath.Join(root, "bin", "sp")}
	for _, p := range []string{in.exe, in.link} {
		if err := os.Mkdir(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(in.exe, []byte(fakeSP(v)), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(in.exe, in.link); err != nil {
		t.Fatal(err)
	}
	replace(t, &version, v)
	replace(t, &upgradeExe, func() (string, error) { return in.link, nil })
	replace(t, &upgradeUnitDirs, nil)
	return in
}

// has checks which sp is installed, and that nothing else is left there.
func (in installed) has(t *testing.T, v string) {
	t.Helper()
	b, err := os.ReadFile(in.exe)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != fakeSP(v) {
		t.Errorf("installed: %q, want version %s", b, v)
	}
	st, err := os.Stat(in.exe)
	if err != nil || st.Mode().Perm() != 0o750 {
		t.Errorf("mode of the binary: %v, %v; want 0750", st.Mode(), err)
	}
	if target, err := os.Readlink(in.link); err != nil || target != in.exe {
		t.Errorf("the symlink is now %q, %v", target, err)
	}
	entries, err := os.ReadDir(filepath.Dir(in.exe))
	if err != nil || len(entries) != 1 {
		t.Errorf("files next to the binary: %v, %v", entries, err)
	}
}

// serve starts g; repo is what upgradeRepo becomes.
func (g *fakeGitHub) serve(t *testing.T) (repo string) {
	t.Helper()
	files := httptest.NewTLSServer(http.HandlerFunc(g.serveFile))
	t.Cleanup(files.Close)
	srv := httptest.NewTLSServer(g)
	t.Cleanup(srv.Close)
	g.storage = files.URL
	replace(t, &upgradeRepo, srv.URL+"/o/r")
	replace(t, &upgradeTransport, srv.Client().Transport)
	return upgradeRepo
}

func runUpgrade(t *testing.T, args ...string) (stdout string, err error) {
	t.Helper()
	stdout, stderr, err := runCLI(t, "", func() error { return cmdUpgrade(args) })
	if strings.Contains(stdout+stderr+fmt.Sprint(err), "hush") {
		t.Errorf("a signed URL or a password was printed: %q, %q, %v", stdout, stderr, err)
	}
	return stdout, err
}

func wantErr(t *testing.T, err error, text string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), text) {
		t.Errorf("error: %v, want one with %q", err, text)
	}
}

func wantOut(t *testing.T, out string, err error, text string) {
	t.Helper()
	if err != nil || !strings.Contains(out, text) {
		t.Errorf("output %q, error %v; want %q", out, err, text)
	}
}

func TestUpgradeToLatest(t *testing.T) {
	in := installSP(t, "0.1.0")
	g := &fakeGitHub{latest: "v0.2.0", releases: map[string]fakeRelease{
		"v0.3.0-rc1": release("v0.3.0-rc1"), "v0.2.0": release("v0.2.0"), "v0.1.0": release("v0.1.0")}}
	g.serve(t)

	out, err := runUpgrade(t, "--check")
	wantOut(t, out, err, "sp 0.2.0 is available, this is 0.1.0")
	in.has(t, "0.1.0")
	if g.binaries() != 0 {
		t.Errorf("--check downloaded sp: %v", g.asked)
	}

	g.asked = nil
	out, err = runUpgrade(t)
	wantOut(t, out, err, "0.1.0 -> 0.2.0")
	in.has(t, "0.2.0")
	// The tag is asked for once, and all the files are of that tag.
	if want := []string{"/releases/latest", "/releases/download/v0.2.0/SHA256SUMS", "/releases/download/v0.2.0/" + upgradeAsset}; !slices.Equal(g.asked, want) {
		t.Errorf("requests: %v, want %v", g.asked, want)
	}

	version, g.asked = "0.2.0", nil
	for _, args := range [][]string{nil, {"--check"}, {"latest"}, {"v0.2.0"}, {"0.2.0"}} {
		out, err = runUpgrade(t, args...)
		wantOut(t, out, err, "already up to date")
	}
	in.has(t, "0.2.0")
	if g.binaries() != 0 {
		t.Errorf("an sp that is up to date downloaded %v", g.asked)
	}

	out, err = runUpgrade(t, "--check", "v0.3.0-rc1")
	wantOut(t, out, err, "to install it: sp upgrade v0.3.0-rc1")
	out, err = runUpgrade(t, "v0.3.0-rc1")
	wantOut(t, out, err, "0.2.0 -> 0.3.0-rc1")
	in.has(t, "0.3.0-rc1")
}

// Only the new sp has the new text of the skill. One that doesn't know of it, from
// before, is installed all the same.
func TestUpgradeUpdatesTheSkill(t *testing.T) {
	for answer, want := range map[string]string{
		"echo taught coding agents to use sp: /x/SKILL.md >&2": "taught coding agents to use sp: /x/SKILL.md\n",
		"echo a usage text >&2; exit 1":                        "sp skills install\n",
	} {
		in := installSP(t, "0.1.0")
		asked := filepath.Join(t.TempDir(), "asked")
		sp := "#!/bin/sh\nif [ \"$1\" = skills ]; then echo \"$*\" >>'" + asked + "'; " + answer + "; exit; fi\necho safepit 0.2.0\n"
		rel := fakeRelease{upgradeAsset: sp}
		rel["SHA256SUMS"] = sumsOf(rel)
		(&fakeGitHub{latest: "v0.2.0", releases: map[string]fakeRelease{"v0.2.0": rel}}).serve(t)

		for _, args := range [][]string{{"--check"}, nil} {
			_, stderr, err := runCLI(t, "", func() error { return cmdUpgrade(args) })
			if err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(asked)
			if args != nil {
				if len(got) > 0 {
					t.Errorf("--check ran %q", got)
				}
				continue
			}
			if string(got) != "skills update\n" || !strings.Contains(stderr, want) || strings.Contains(stderr, "a usage text") {
				t.Errorf("ran %q and said %q, want %q", got, stderr, want)
			}
		}
		if got, _ := os.ReadFile(in.exe); string(got) != sp {
			t.Errorf("installed %q", got)
		}
	}
}

func TestUpgradeNeverGoesBackUnasked(t *testing.T) {
	in := installSP(t, "0.3.0-rc10")
	g := &fakeGitHub{latest: "v0.2.0", releases: map[string]fakeRelease{
		"v0.3.0-rc2": release("v0.3.0-rc2"), "v0.2.0": release("v0.2.0"), "v0.1.0": release("v0.1.0")}}
	g.serve(t)
	for _, args := range [][]string{nil, {"--check"}} {
		out, err := runUpgrade(t, args...)
		wantOut(t, out, err, "newer than the latest release, 0.2.0")
		in.has(t, "0.3.0-rc10")
	}
	out, err := runUpgrade(t, "v0.1.0")
	wantOut(t, out, err, "0.3.0-rc10 -> 0.1.0")
	in.has(t, "0.1.0")

	version = "dev"
	_, err = runUpgrade(t)
	wantErr(t, err, "cannot be compared")
	in.has(t, "0.1.0")
}

func TestUpgradeNothingToFind(t *testing.T) {
	in := installSP(t, "0.1.0")
	g := &fakeGitHub{releases: map[string]fakeRelease{"v0.2.0-rc1": release("v0.2.0-rc1")}}
	repo := g.serve(t)
	_, err := runUpgrade(t)
	wantErr(t, err, "has no final release yet")
	for _, args := range [][]string{{"v9.9.9"}, {"--check", "v9.9.9"}} {
		_, err = runUpgrade(t, args...)
		wantErr(t, err, "there is no release v9.9.9")
	}
	for _, tag := range []string{"nightly", "v1.2", "v1.2.3%2Fx"} {
		g.latest = tag
		_, err = runUpgrade(t)
		wantErr(t, err, "not a version")
	}
	// A private repository, or none.
	upgradeRepo = repo + "-gone"
	_, err = runUpgrade(t)
	wantErr(t, err, "was not found")
	in.has(t, "0.1.0")
}

func TestUpgradeRedirects(t *testing.T) {
	in := installSP(t, "0.1.0")
	g := &fakeGitHub{latest: "v0.2.0", releases: map[string]fakeRelease{"v0.2.0": release("v0.2.0")}}
	repo := g.serve(t)
	storage := g.storage

	plainAsked := 0
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainAsked++
		g.serveFile(w, r)
	}))
	defer plain.Close()
	g.storage = plain.URL
	_, err := runUpgrade(t)
	wantErr(t, err, "not https")
	g.storage = repo + "/releases/download/v0.2.0/SHA256SUMS?" // back to itself
	g.asked = nil
	_, err = runUpgrade(t)
	wantErr(t, err, "too many redirects")
	if len(g.asked) != 1+6 {
		t.Errorf("a redirect loop took %d requests, want 7", len(g.asked))
	}
	g.storage = storage

	// A repository that was renamed, and one that leads out of https.
	to := repo
	moved := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, to+strings.TrimPrefix(r.URL.Path, "/old"), http.StatusMovedPermanently)
	}))
	defer moved.Close()
	upgradeRepo = moved.URL + "/old"
	to = plain.URL
	_, err = runUpgrade(t)
	wantErr(t, err, "not https")
	to = plain.URL + "/releases/tag/v0.2.0?"
	_, err = runUpgrade(t)
	wantErr(t, err, "not https")
	if plainAsked != 0 {
		t.Error("a redirect to plain http was followed")
	}
	in.has(t, "0.1.0")
	to = repo
	out, err := runUpgrade(t)
	wantOut(t, out, err, "0.1.0 -> 0.2.0")
	in.has(t, "0.2.0")
}

// Whatever is wrong with a release, the installed sp stays.
func TestUpgradeRefusesBadFiles(t *testing.T) {
	with := func(change func(f fakeRelease)) fakeRelease {
		rel := release("v0.2.0")
		delete(rel, "SHA256SUMS")
		change(rel)
		if _, ok := rel["SHA256SUMS"]; !ok {
			rel["SHA256SUMS"] = sumsOf(rel)
		}
		return rel
	}
	for _, tc := range []struct {
		name, err string
		rel       fakeRelease
	}{
		{"corrupted", "checksum mismatch", with(func(f fakeRelease) {
			f["SHA256SUMS"] = sumsOf(f)
			f[upgradeAsset] += "x"
		})},
		{"not for this machine", "has no " + upgradeAsset, with(func(f fakeRelease) { delete(f, upgradeAsset) })},
		{"listed but missing", "there is no " + upgradeAsset, with(func(f fakeRelease) {
			f["SHA256SUMS"] = sumsOf(f)
			delete(f, upgradeAsset)
		})},
		{"no checksums", "with a SHA256SUMS", func() fakeRelease {
			rel := release("v0.2.0")
			delete(rel, "SHA256SUMS")
			return rel
		}()},
		{"does not run", "does not run", with(func(f fakeRelease) { f[upgradeAsset] = "#!/bin/sh\nexit 1\n" })},
		{"another program", "does not answer", with(func(f fakeRelease) { f[upgradeAsset] = "#!/bin/sh\necho hello\n" })},
		{"another version", "not 0.2.0", with(func(f fakeRelease) { f[upgradeAsset] = fakeSP("0.0.1") })},
		{"too large", "larger than", with(func(f fakeRelease) { f[upgradeAsset] += strings.Repeat("#", 2000) })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := installSP(t, "0.1.0")
			replace(t, &maxBinaryBytes, 1000)
			(&fakeGitHub{latest: "v0.2.0", releases: map[string]fakeRelease{"v0.2.0": tc.rel}}).serve(t)
			_, err := runUpgrade(t)
			wantErr(t, err, tc.err)
			in.has(t, "0.1.0")
		})
	}
}

func TestUpgradeInterrupted(t *testing.T) {
	in := installSP(t, "0.1.0")
	rel := release("v0.2.0")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := &fakeGitHub{latest: "v0.2.0", releases: map[string]fakeRelease{"v0.2.0": rel}}
	g.file = func(w http.ResponseWriter, r *http.Request, name string) {
		if name != upgradeAsset {
			w.Write([]byte(rel[name]))
			return
		}
		w.Write([]byte("#!/bin/sh"))
		w.(http.Flusher).Flush()
		cancel()
		<-r.Context().Done()
	}
	g.serve(t)
	_, _, err := runCLI(t, "", func() error { return upgrade(ctx, "", false) })
	wantErr(t, err, "canceled")
	in.has(t, "0.1.0")
}

func TestUpgradeUnwritableDirectory(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes everywhere")
	}
	in := installSP(t, "0.1.0")
	g := &fakeGitHub{latest: "v0.2.0", releases: map[string]fakeRelease{"v0.2.0": release("v0.2.0")}}
	g.serve(t)
	dir := filepath.Dir(in.exe)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	_, err := runUpgrade(t)
	wantErr(t, err, "cannot write to "+dir)
	in.has(t, "0.1.0")
	if g.binaries() != 0 {
		t.Error("the binary was downloaded although it could not be written")
	}
}

func TestUpgradeRefusesServerBinary(t *testing.T) {
	in := installSP(t, "0.1.0")
	(&fakeGitHub{latest: "v0.2.0", releases: map[string]fakeRelease{"v0.2.0": release("v0.2.0")}}).serve(t)
	units := t.TempDir()
	upgradeUnitDirs = []string{filepath.Join(units, "none"), units}
	unit := filepath.Join(units, "safepit-gateway@.service")
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Through the symlink too.
	for _, start := range []string{in.exe, in.link, "-" + in.exe} {
		write(unit, "[Service]\nExecStart="+start+" server --listen=:8080\n")
		_, err := runUpgrade(t)
		wantErr(t, err, "is run by safepit-gateway@.service")
		in.has(t, "0.1.0")
		out, err := runUpgrade(t, "--check")
		wantOut(t, out, err, "sp 0.2.0 is available")
	}
	write(unit, "[Service]\nExecStart=/usr/bin/true\n")
	write(filepath.Join(units, "safepit-server.service.d", "local.conf"), "[Service]\nExecStart=\nExecStart="+in.exe+" server\n")
	_, err := runUpgrade(t)
	wantErr(t, err, "is run by local.conf")
	in.has(t, "0.1.0")
	// A server with another sp does not matter.
	write(filepath.Join(units, "safepit-server.service.d", "local.conf"), "")
	out, err := runUpgrade(t)
	wantOut(t, out, err, "0.1.0 -> 0.2.0")
	in.has(t, "0.2.0")
}

func TestUpgradeFromReleaseDirectory(t *testing.T) {
	in := installSP(t, "0.2.0")
	replace(t, &upgradeRepo, "https://github.invalid") // never asked
	dir := t.TempDir()
	serve := func(rel fakeRelease) {
		t.Helper()
		for name, body := range rel {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	for _, base := range []string{srv.URL, srv.URL + "/", "file://" + dir} {
		t.Setenv("SAFEPIT_DOWNLOAD_URL", base)
		serve(release("v0.2.0"))
		if err := os.WriteFile(in.exe, []byte(fakeSP("0.2.0")), 0o750); err != nil {
			t.Fatal(err)
		}
		version = "0.2.0"
		out, err := runUpgrade(t)
		wantOut(t, out, err, "sp 0.2.0 is already up to date")
		_, err = runUpgrade(t, "v0.3.0")
		wantErr(t, err, "holds sp 0.2.0, not 0.3.0")

		serve(release("v0.1.0"))
		_, err = runUpgrade(t)
		wantErr(t, err, "older than this one")
		in.has(t, "0.2.0")
		_, err = runUpgrade(t, "v0.3.0")
		wantErr(t, err, "not 0.3.0")
		in.has(t, "0.2.0")

		serve(release("v0.3.0"))
		out, err = runUpgrade(t, "--check")
		wantOut(t, out, err, "another build of sp")
		in.has(t, "0.2.0")
		out, err = runUpgrade(t)
		wantOut(t, out, err, "0.2.0 -> 0.3.0")
		in.has(t, "0.3.0")

		version = "0.3.0"
		serve(release("v0.1.0"))
		out, err = runUpgrade(t, "v0.1.0")
		wantOut(t, out, err, "0.3.0 -> 0.1.0")
		in.has(t, "0.1.0")
	}

	t.Setenv("SAFEPIT_DOWNLOAD_URL", srv.URL+"/none")
	_, err := runUpgrade(t)
	wantErr(t, err, "HTTP 404")
}

func TestUpgradeDownloadURLRules(t *testing.T) {
	in := installSP(t, "0.1.0")
	for _, bad := range []string{
		"http://example.com/r", "http://localhost:hush@example.com/r", "http://user:hush@127.0.0.1/r", "ftp://example.com",
		"example.com/r", "file://srv/r", "file:/srv/r", "https://", "https://user:hu?hush@example.com/r", "https://example.com/a b?hush",
	} {
		t.Setenv("SAFEPIT_DOWNLOAD_URL", bad)
		_, err := runUpgrade(t)
		wantErr(t, err, "SAFEPIT_DOWNLOAD_URL")
		if err != nil && strings.Contains(err.Error(), "hush") {
			t.Errorf("the error for %q shows a password: %v", bad, err)
		}
	}
	src, err := releaseDirectory("https://user:hush@example.com/r?key=hush")
	if err != nil || src.name != "https://example.com/r" {
		t.Errorf("shown as %q, %v", src.name, err)
	}
	in.has(t, "0.1.0")
}

func TestUpgradeArguments(t *testing.T) {
	in := installSP(t, "0.1.0")
	replace(t, &upgradeRepo, "https://github.invalid")
	for _, bad := range []string{"1.2", "v1.2.3/../x", "v1.2.3?x", "main", "v1.2.3-"} {
		_, err := runUpgrade(t, bad)
		wantErr(t, err, "must look like")
	}
	_, err := runUpgrade(t, "v1.2.3", "v1.2.4")
	wantErr(t, err, "unexpected argument")
	if _, stderr, err := runCLI(t, "", func() error { return cmdUpgrade([]string{"-h"}) }); err != nil || !strings.Contains(stderr, "usage: sp upgrade") {
		t.Errorf("-h: %q, %v", stderr, err)
	}
	in.has(t, "0.1.0")
}

func TestCompareVersions(t *testing.T) {
	ordered := []string{
		"0.0.9", "0.1.0-alpha", "0.1.0-alpha.1", "0.1.0-alpha.beta", "0.1.0-beta", "0.1.0-beta.2", "0.1.0-beta.11",
		"0.1.0-rc1", "0.1.0-rc2", "0.1.0-rc10", "0.1.0", "0.1.1", "0.2.0", "0.10.0", "1.0.0-rc.2", "1.0.0-rc.10", "1.0.0",
		"99999999999999999999.0.0", "100000000000000000000.0.0",
	}
	for i, a := range ordered {
		if !versionPattern.MatchString(a) {
			t.Errorf("%s is not a version", a)
		}
		for j, b := range ordered {
			got := compareVersions(a, b)
			if got < 0 != (i < j) || got > 0 != (i > j) {
				t.Errorf("compareVersions(%s, %s) = %d", a, b, got)
			}
		}
	}
	if compareVersions("0.1.0-rc01", "0.1.0-rc1") != 0 {
		t.Error("rc01 and rc1 differ")
	}
}
