package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/templates"
)

// templateTar is a template whose guest-agent is of a version, for arm64 unless
// machine says something else.
func templateTar(t testing.TB, v, text string, machine byte) string {
	t.Helper()
	agent := "\x7fELF\x02\x01\x01" + strings.Repeat("\x00", 11) + string([]byte{machine, 0}) + "guest-agent " + v + "\n"
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	for _, f := range [][2]string{{"sbin/guest-agent", agent}, {"etc/version", text}} {
		err := tw.WriteHeader(&tar.Header{Name: f[0], Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(f[1])), Uid: os.Getuid(), Gid: os.Getgid()})
		if _, werr := io.WriteString(tw, f[1]); err != nil || werr != nil {
			t.Fatal(err, werr)
		}
	}
	if err := errors.Join(tw.Close(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func hexSum(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

// templateRelease is a release with these templates for arm64.
func templateRelease(files map[string]string) fakeRelease {
	r := fakeRelease{"safepit-linux-arm64": "sp"}
	for name, body := range files {
		r[name+"-rootfs-arm64.tar.gz"] = body
	}
	r["SHA256SUMS"] = sumsOf(r)
	return r
}

// server is the data directory of one that runs sandboxes with rt. Its disk is
// real, its mkfs.ext4 only keeps the file etc/version of the tree.
func templateServer(t *testing.T, rt string) (data string) {
	t.Helper()
	data = t.TempDir()
	sub := map[string]string{templates.Firecracker: "vms", templates.GVisor: "containers"}[rt]
	bin := t.TempDir()
	mkfs := "#!/bin/sh\nwhile [ $# -gt 2 ]; do shift; done\ncat \"$1/etc/version\" > \"$2\"\n"
	if err := errors.Join(os.Mkdir(filepath.Join(data, sub), 0o700), os.WriteFile(filepath.Join(bin, "mkfs.ext4"), []byte(mkfs), 0o755)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("SAFEPIT_DATA_DIR", data)
	t.Setenv("SAFEPIT_DOWNLOAD_URL", "")
	replace(t, &version, "0.2.0")
	replace(t, &pullIsRoot, func() bool { return true })
	replace(t, &pullArch, "arm64")
	replace(t, &pullSelectRuntime, func() (string, error) { return "", errors.New("no runtime here") })
	return data
}

func installedVersion(data, rt, name string) string {
	p := filepath.Join(data, "templates", name, "rootfs.ext4")
	if rt == templates.GVisor {
		p = filepath.Join(data, "templates", name, "rootfs", "etc", "version")
	}
	b, _ := os.ReadFile(p)
	return string(b)
}

func runPull(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	stdout, stderr, err = runCLI(t, "", func() error { return cmdTemplate(append([]string{"pull"}, args...)) })
	if strings.Contains(stdout+stderr+fmt.Sprint(err), "hush") {
		t.Errorf("a signed URL or a password was printed: %q, %q, %v", stdout, stderr, err)
	}
	return stdout, stderr, err
}

// leftovers are the files of a pull that did not end well.
func leftovers(t *testing.T, data string) []string {
	t.Helper()
	var out []string
	for _, p := range []string{"templates/.*", "templates/*/.*"} {
		l, err := filepath.Glob(filepath.Join(data, p))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range l {
			if filepath.Base(f) != ".lock" {
				out = append(out, f)
			}
		}
	}
	return out
}

func TestTemplatePull(t *testing.T) {
	for rt, name := range map[string]string{templates.Firecracker: "docker", templates.GVisor: "base"} {
		t.Run(rt, func(t *testing.T) {
			data := templateServer(t, rt)
			g := &fakeGitHub{latest: "v0.3.0", releases: map[string]fakeRelease{
				"v0.2.0": templateRelease(map[string]string{name: templateTar(t, "0.2.0", "two", 183)}),
				"v0.3.0": templateRelease(map[string]string{name: templateTar(t, "0.3.0", "three", 183)}),
			}}
			g.serve(t)

			out, msg, err := runPull(t, name)
			wantOut(t, out, err, "installed template "+name+" for "+rt)
			if got := installedVersion(data, rt, name); got != "two" {
				t.Fatalf("installed %q; %s", got, msg)
			}
			if !strings.Contains(msg, "No restart is needed: sp create --template "+name) {
				t.Errorf("stderr: %q", msg)
			}
			if slices.Contains(g.asked, "/releases/latest") {
				t.Error("it asked for the latest release, not its own")
			}

			// Again: nothing to download.
			n := len(g.asked)
			out, _, err = runPull(t, "--data-dir", data, name)
			wantOut(t, out, err, "template "+name+" is already up to date")
			if len(g.asked) != n+1 {
				t.Errorf("asked again for: %v", g.asked[n:])
			}

			// The sp of the next release.
			version = "0.3.0"
			_, msg, err = runPull(t, name)
			if rt == templates.GVisor {
				wantErr(t, err, "add --replace")
				if installedVersion(data, rt, name) != "two" {
					t.Error("replaced without being told to")
				}
				_, msg, err = runPull(t, name, "--replace")
			}
			if err != nil || installedVersion(data, rt, name) != "three" || !strings.Contains(msg, "sp rebuild") {
				t.Errorf("upgrade: %q, %v, %q", installedVersion(data, rt, name), err, msg)
			}
			if l := leftovers(t, data); len(l) != 0 {
				t.Errorf("left: %v", l)
			}
		})
	}
}

// Whatever a release or the way to it does, the template that is there stays.
func TestTemplatePullFaults(t *testing.T) {
	good := templateTar(t, "0.2.0", "new", 183)
	body := func(s string) func(http.ResponseWriter, *http.Request, string) {
		return func(w http.ResponseWriter, _ *http.Request, _ string) { io.WriteString(w, s) }
	}
	for name, c := range map[string]struct {
		archive string // what SHA256SUMS is about
		file    func(w http.ResponseWriter, r *http.Request, name string)
		change  func(*fakeGitHub)
		want    string
	}{
		"other bytes":   {file: body(good + "x"), want: "checksum mismatch"},
		"an error page": {file: body("<html>"), want: "checksum mismatch"},
		"cut": {file: func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.Header().Set("Content-Length", fmt.Sprint(len(good)))
			io.WriteString(w, good[:len(good)/2])
		}, want: "unexpected EOF"},
		"HTTP 500": {file: func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(500) }, want: "HTTP 500"},
		"HTTP 404": {file: func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(404) }, want: "there is no docker-rootfs-arm64.tar.gz"},
		"plain http": {file: func(w http.ResponseWriter, r *http.Request, _ string) {
			http.Redirect(w, r, "http://127.0.0.1:1/x", 302)
		}, want: "not https"},
		"no release":     {change: func(g *fakeGitHub) { delete(g.releases, "v0.2.0") }, want: "there is no release v0.2.0"},
		"other release":  {archive: templateTar(t, "0.1.9", "new", 183), want: "another release"},
		"other machine":  {archive: templateTar(t, "0.2.0", "new", 62), want: "another architecture"},
		"not an archive": {archive: "hello", want: "nothing was changed"},
	} {
		t.Run(name, func(t *testing.T) {
			data := templateServer(t, templates.Firecracker)
			old := templateTar(t, "0.1.0", "old", 183)
			if c.archive == "" {
				c.archive = good
			}
			g := &fakeGitHub{releases: map[string]fakeRelease{
				"v0.1.0": templateRelease(map[string]string{"docker": old}), "v0.2.0": templateRelease(map[string]string{"docker": c.archive}),
			}}
			g.serve(t)
			version = "0.1.0"
			if _, _, err := runPull(t, "docker"); err != nil {
				t.Fatal(err)
			}
			version = "0.2.0"
			if c.change != nil {
				c.change(g)
			}
			if c.file != nil {
				g.file = func(w http.ResponseWriter, r *http.Request, name string) {
					if name == "SHA256SUMS" {
						io.WriteString(w, g.releases["v0.2.0"][name])
						return
					}
					c.file(w, r, name)
				}
			}
			out, _, err := runPull(t, "docker")
			wantErr(t, err, c.want)
			wantErr(t, err, "nothing was changed")
			if out != "" || installedVersion(data, templates.Firecracker, "docker") != "old" {
				t.Errorf("%q; installed: %q", out, installedVersion(data, templates.Firecracker, "docker"))
			}
			if l := leftovers(t, data); len(l) != 0 {
				t.Errorf("left: %v", l)
			}
		})
	}
}

// Ctrl-C in a download that hangs.
func TestTemplatePullStopped(t *testing.T) {
	data := templateServer(t, templates.Firecracker)
	good := templateTar(t, "0.2.0", "new", 183)
	g := &fakeGitHub{releases: map[string]fakeRelease{"v0.2.0": templateRelease(map[string]string{"docker": good})}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g.file = func(w http.ResponseWriter, r *http.Request, name string) {
		if name == "SHA256SUMS" {
			io.WriteString(w, g.releases["v0.2.0"][name])
			return
		}
		io.WriteString(w, good[:20])
		w.(http.Flusher).Flush()
		cancel()
		<-r.Context().Done()
	}
	g.serve(t)
	_, _, err := runCLI(t, "", func() error {
		return pullTemplate(ctx, pullRequest{name: "docker", dataDir: data, runtime: "auto"})
	})
	wantErr(t, err, "canceled")
	if l := leftovers(t, data); len(l) != 0 || installedVersion(data, templates.Firecracker, "docker") != "" {
		t.Errorf("left: %v", l)
	}
}

func TestTemplatePullRefuses(t *testing.T) {
	data := templateServer(t, templates.Firecracker)
	g := &fakeGitHub{releases: map[string]fakeRelease{"v0.2.0": templateRelease(map[string]string{"base": templateTar(t, "0.2.0", "b", 183), "coding-agent": "x"})}}
	g.serve(t)
	for _, c := range []struct {
		args string
		want []string
	}{
		{"", []string{"usage: sp template pull"}},
		{"../base", []string{"not a name"}},
		{"base extra", []string{"extra"}},
		{"desktop", []string{"Chrome", "only their makers", "make rootfs TEMPLATE=desktop ARCH=arm64 FORMAT=tar VERSION=0.2.0", "sp template pull desktop --from"}},
		{"t3os", []string{"Claude Code", "TEMPLATE=t3os"}},
		{"navi", []string{"Claude Code", "TEMPLATE=navi"}},
		// As every release so far.
		{"docker", []string{"release v0.2.0 has no template docker for arm64 (it has base, coding-agent)", "TEMPLATE=docker"}},
		{"github-runner", []string{"release v0.2.0 has no template github-runner", "TEMPLATE=github-runner"}},
		{"github-runner --runtime gvisor", []string{"only with Firecracker"}},
		{"playwright", []string{"has no template playwright", "templates/README.md"}},
		{"docker --runtime gvisor", []string{"only with Firecracker"}},
		{"docker --runtime local", []string{"unknown runtime"}},
		{"base --data-dir " + data + "/missing", []string{"not the data directory"}},
		{"base --from x.tar", []string{"--from and --sha256 go together"}},
		{"base --sha256 " + strings.Repeat("a", 64), []string{"go together"}},
		{"base --from x.tar --sha256 abc", []string{"64 hexadecimal"}},
		{"base --from http://example.com/x.tar --sha256 " + strings.Repeat("a", 64), []string{"--from must use https"}},
	} {
		_, _, err := runPull(t, strings.Fields(c.args)...)
		for _, want := range c.want {
			wantErr(t, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "playwright ARCH") {
			t.Errorf("steps for what can't be built: %v", err)
		}
	}
	if l, _ := filepath.Glob(filepath.Join(data, "templates", "[a-z]*")); len(l) != 0 {
		t.Errorf("installed: %v", l)
	}
	replace(t, &pullIsRoot, func() bool { return false })
	_, _, err := runPull(t, "base")
	wantErr(t, err, "as root")
	pullIsRoot = func() bool { return true }
	replace(t, &version, "dev")
	_, _, err = runPull(t, "docker")
	wantErr(t, err, `calls itself "dev"`)
}

// What selfhost.sh installed is its to upgrade; other files only with --replace.
func TestTemplatePullOverOthers(t *testing.T) {
	data := templateServer(t, templates.Firecracker)
	g := &fakeGitHub{releases: map[string]fakeRelease{"v0.2.0": templateRelease(map[string]string{"coding-agent": templateTar(t, "0.2.0", "new", 183)})}}
	g.serve(t)
	img, stamp := filepath.Join(data, "templates", "coding-agent", "rootfs.ext4"), filepath.Join(data, "selfhost", "template-coding-agent-firecracker")
	if err := errors.Join(os.MkdirAll(filepath.Dir(img), 0o755), os.WriteFile(img, []byte("mine"), 0o644),
		os.Mkdir(filepath.Dir(stamp), 0o700), os.WriteFile(stamp, []byte("abc\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	_, _, err := runPull(t, "coding-agent", "--replace")
	wantErr(t, err, "selfhost.sh")
	if err := os.Remove(stamp); err != nil {
		t.Fatal(err)
	}
	_, _, err = runPull(t, "coding-agent")
	wantErr(t, err, "--replace")
	if got := installedVersion(data, templates.Firecracker, "coding-agent"); got != "mine" {
		t.Errorf("installed: %q", got)
	}
	out, msg, err := runPull(t, "coding-agent", "--replace")
	wantOut(t, out, err, "installed template coding-agent")
	if got := installedVersion(data, templates.Firecracker, "coding-agent"); got != "new" || !strings.Contains(msg, "without Claude Code") {
		t.Errorf("installed: %q, %q", got, msg)
	}
}

// On a server that selfhost.sh doesn't upgrade (one with TLS), --take-over
// gives its templates to sp template pull, and selfhost.sh counts them no more.
// coding-agent may have agents that the release can't, so only with --replace.
func TestTemplatePullTakeOver(t *testing.T) {
	data := templateServer(t, templates.Firecracker)
	g := &fakeGitHub{releases: map[string]fakeRelease{"v0.2.0": templateRelease(map[string]string{
		"base": templateTar(t, "0.2.0", "new base", 183), "coding-agent": templateTar(t, "0.2.0", "new agent", 183)})}}
	g.serve(t)
	stampOf := func(name string) string { return filepath.Join(data, "selfhost", "template-"+name+"-firecracker") }
	for _, name := range []string{"base", "coding-agent"} {
		img := filepath.Join(data, "templates", name, "rootfs.ext4")
		if err := errors.Join(os.MkdirAll(filepath.Dir(img), 0o755), os.WriteFile(img, []byte("selfhost"), 0o644),
			os.MkdirAll(filepath.Dir(stampOf(name)), 0o700), os.WriteFile(stampOf(name), []byte("abc\n"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := runPull(t, "base")
	wantErr(t, err, "--take-over")

	out, msg, err := runPull(t, "base", "--take-over")
	wantOut(t, out, err, "installed template base")
	if got := installedVersion(data, templates.Firecracker, "base"); got != "new base" || !strings.Contains(msg, "sp server upgrade upgrade it") {
		t.Errorf("installed: %q, %q", got, msg)
	}
	if _, err := os.Stat(stampOf("base")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("selfhost.sh still counts it: %v", err)
	}
	out, _, err = runPull(t, "base")
	wantOut(t, out, err, "already up to date")

	_, _, err = runPull(t, "coding-agent", "--take-over")
	wantErr(t, err, "Claude Code")
	if got := installedVersion(data, templates.Firecracker, "coding-agent"); got != "selfhost" {
		t.Errorf("changed: %q", got)
	}
	if _, err := os.Stat(stampOf("coding-agent")); err != nil {
		t.Errorf("the stamp went: %v", err)
	}
	out, _, err = runPull(t, "coding-agent", "--take-over", "--replace")
	wantOut(t, out, err, "installed template coding-agent")
	if got := installedVersion(data, templates.Firecracker, "coding-agent"); got != "new agent" {
		t.Errorf("installed: %q", got)
	}
}

func TestTemplatePullFrom(t *testing.T) {
	data := templateServer(t, templates.Firecracker)
	replace(t, &upgradeRepo, "https://github.invalid") // never asked
	a, b := templateTar(t, "0.2.0", "a", 183), templateTar(t, "0.1.0", "b", 183)
	path := filepath.Join(t.TempDir(), "desktop-rootfs-arm64.tar.gz")
	if err := os.WriteFile(path, []byte(a), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := runPull(t, "desktop", "--from", path, "--sha256", hexSum(b))
	wantErr(t, err, "checksum mismatch")
	_, _, err = runPull(t, "desktop", "--from", filepath.Dir(path), "--sha256", hexSum(a))
	wantErr(t, err, "is not a file")
	out, _, err := runPull(t, "desktop", "--from", path, "--sha256", strings.ToUpper(hexSum(a)))
	wantOut(t, out, err, "installed template desktop")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "signature=hush" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		io.WriteString(w, b)
	}))
	defer srv.Close()
	_, _, err = runPull(t, "desktop", "--from", srv.URL+"/d.tar?signature=hush2", "--sha256", hexSum(b))
	wantErr(t, err, "HTTP 403")
	// Of another version: their file, so only a warning.
	out, msg, err := runPull(t, "desktop", "--from", srv.URL+"/d.tar?signature=hush", "--sha256", hexSum(b))
	wantOut(t, out, err, "installed template desktop")
	if installedVersion(data, templates.Firecracker, "desktop") != "b" || !strings.Contains(msg, "warning: the guest agent") {
		t.Errorf("stderr: %q", msg)
	}
}

// A release directory, as install.sh takes it: also over plain http on loopback.
func TestTemplatePullDirectory(t *testing.T) {
	data := templateServer(t, templates.GVisor)
	replace(t, &upgradeRepo, "https://github.invalid")
	dist := t.TempDir()
	for name, body := range templateRelease(map[string]string{"base": templateTar(t, "0.2.0", "dir", 183)}) {
		if err := os.WriteFile(filepath.Join(dist, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dist)))
	defer srv.Close()
	t.Setenv("SAFEPIT_DOWNLOAD_URL", srv.URL)
	out, _, err := runPull(t, "base")
	wantOut(t, out, err, "installed template base for gvisor")
	t.Setenv("SAFEPIT_DOWNLOAD_URL", "file://"+dist)
	out, _, err = runPull(t, "base")
	wantOut(t, out, err, "already up to date")
	if got := installedVersion(data, templates.GVisor, "base"); got != "dir" {
		t.Errorf("installed: %q", got)
	}
}

func TestPullRuntime(t *testing.T) {
	data := t.TempDir()
	answer, fail := "gvisor", error(nil)
	replace(t, &pullSelectRuntime, func() (string, error) { return answer, fail })
	is := func(asked, want, wantError string) {
		t.Helper()
		got, err := pullRuntime(pullRequest{dataDir: data, runtime: asked})
		if got != want || (wantError == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), wantError) {
			t.Errorf("%s: %q, %v", asked, got, err)
		}
	}
	is("auto", "gvisor", "") // a server that never started: what it would choose
	answer = "local"
	is("auto", "", "run sp template pull on the server")
	fail = errors.New("nothing here")
	is("auto", "", "--runtime firecracker or --runtime gvisor")
	is("firecracker", "firecracker", "")
	if err := os.Mkdir(filepath.Join(data, "vms"), 0o700); err != nil {
		t.Fatal(err)
	}
	is("auto", "firecracker", "")
	if err := os.Mkdir(filepath.Join(data, "containers"), 0o700); err != nil {
		t.Fatal(err)
	}
	is("auto", "", "nothing here") // it ran with both
	is("gvisor", "gvisor", "")
}

func TestTemplateCommand(t *testing.T) {
	for args, want := range map[string]string{"": "usage: sp template", "push x": "unknown command", "pull -h": "", "-h": "", "ls -h": ""} {
		_, msg, err := runCLI(t, "", func() error { return cmdTemplate(strings.Fields(args)) })
		if want == "" && (err != nil || !strings.Contains(msg, "usage: sp template")) || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%q: %q, %v", args, msg, err)
		}
	}
}
