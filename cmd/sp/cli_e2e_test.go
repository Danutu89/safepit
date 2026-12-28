package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

func startCLIApp(t *testing.T) *app.App {
	t.Helper()
	setupTestHome(t)
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	a, err := app.Start(context.Background(), app.Config{
		Role:    "all",
		Runtime: "local",
		Domain:  "safepit-cli.test",
		Store:   "memory",
		Logger:  lg,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func runCLI(t *testing.T, in string, fn func() error) (stdout, stderr string, err error) {
	t.Helper()
	oldIn, oldOut, oldErr := cliIn, cliOut, cliErr
	defer func() { cliIn, cliOut, cliErr = oldIn, oldOut, oldErr }()
	var ob, eb bytes.Buffer
	cliIn = strings.NewReader(in)
	cliOut, cliErr = &ob, &eb
	err = fn()
	return ob.String(), eb.String(), err
}

func runExecCLI(t *testing.T, in string, args []string) (code int, stdout, stderr string, err error) {
	t.Helper()
	oldIn, oldOut, oldErr := cliIn, cliOut, cliErr
	defer func() { cliIn, cliOut, cliErr = oldIn, oldOut, oldErr }()
	var ob, eb bytes.Buffer
	cliIn = strings.NewReader(in)
	cliOut, cliErr = &ob, &eb
	code, err = cmdExec(args)
	return code, ob.String(), eb.String(), err
}

func loginCLI(t *testing.T, a *app.App) {
	t.Helper()
	_, stderr, err := runCLI(t, a.APIKey+"\n", func() error {
		return cmdLogin([]string{"--url", a.URL})
	})
	if err != nil {
		t.Fatalf("login: %v (stderr %q)", err, stderr)
	}
}

func createCLI(t *testing.T, extra ...string) string {
	t.Helper()
	args := append([]string{"--json"}, extra...)
	out, stderr, err := runCLI(t, "", func() error { return cmdCreate(args) })
	if err != nil {
		t.Fatalf("create %v: %v (stderr %q)", args, err, stderr)
	}
	var sb proto.Sandbox
	if err := json.Unmarshal([]byte(out), &sb); err != nil || sb.ID == "" {
		t.Fatalf("create --json output %q: %v", out, err)
	}
	return sb.ID
}

func TestCLILoginCreateLsRm(t *testing.T) {
	a := startCLIApp(t)
	// Without a key, commands fail with an actionable error.
	_, _, err := runCLI(t, "", func() error { return cmdCreate(nil) })
	if err == nil || !strings.Contains(err.Error(), "no API key set") {
		t.Fatalf("create without key: %v", err)
	}
	loginCLI(t, a)
	path, _ := cliConfigPath()
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("config file: %v %v", st, err)
	}

	// create prints only the id.
	out, stderr, err := runCLI(t, "", func() error { return cmdCreate(nil) })
	if err != nil {
		t.Fatalf("create: %v %q", err, stderr)
	}
	id := strings.TrimSpace(out)
	if out != id+"\n" || !strings.HasPrefix(id, "sb") {
		t.Fatalf("create default output: %q", out)
	}

	// create --json with flags.
	out, stderr, err = runCLI(t, "", func() error {
		return cmdCreate([]string{"--json", "--template", "base", "--timeout", "30m", "-e", "FOO=bar", "--metadata", "task=42"})
	})
	if err != nil {
		t.Fatalf("create --json: %v %q", err, stderr)
	}
	var sb proto.Sandbox
	if err := json.Unmarshal([]byte(out), &sb); err != nil {
		t.Fatalf("create json: %v %q", err, out)
	}
	if sb.Template != "base" || sb.Metadata["task"] != "42" || sb.ExpiresAt == nil {
		t.Fatalf("create --json fields: %+v", sb)
	}

	// Bad flags/args produce short errors.
	if err := func() error {
		_, _, err := runCLI(t, "", func() error { return cmdCreate([]string{"--timeout", "500ms"}) })
		return err
	}(); err == nil || !strings.Contains(err.Error(), "at least 1s") {
		t.Fatalf("short timeout: %v", err)
	}
	if err := func() error {
		_, _, err := runCLI(t, "", func() error { return cmdCreate([]string{"--template", "nope"}) })
		return err
	}(); err == nil || !strings.Contains(err.Error(), "unknown template") {
		t.Fatalf("unknown template: %v", err)
	}

	// ls table, --json and -q.
	out, _, err = runCLI(t, "", func() error { return cmdLs(nil) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ID", "STATE", "TEMPLATE", "NODE", "AGE", "EXPIRES", id, sb.ID, "base", "running", "in 30m"} {
		if !strings.Contains(out, want) {
			t.Errorf("ls table missing %q:\n%s", want, out)
		}
	}
	out, _, err = runCLI(t, "", func() error { return cmdLs([]string{"--json"}) })
	if err != nil {
		t.Fatal(err)
	}
	var list []proto.Sandbox
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list) != 2 {
		t.Fatalf("ls --json: %v %q", err, out)
	}
	out, _, err = runCLI(t, "", func() error { return cmdLs([]string{"-q"}) })
	if err != nil {
		t.Fatal(err)
	}
	if len(strings.Split(strings.TrimSpace(out), "\n")) != 2 {
		t.Fatalf("ls -q output: %q", out)
	}

	// rm continues after a failure and reports both stderr lines.
	id2 := createCLI(t)
	_, stderr, err = runCLI(t, "", func() error {
		return cmdRm([]string{id, "sbmissing", id2})
	})
	if err == nil || !strings.Contains(err.Error(), "1 of 3") {
		t.Fatalf("rm summary error: %v", err)
	}
	if !strings.Contains(stderr, "sbmissing") || !strings.Contains(stderr, "not found") {
		t.Fatalf("rm stderr: %q", stderr)
	}
	out, _, err = runCLI(t, "", func() error { return cmdLs([]string{"-q"}) })
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != sb.ID {
		t.Fatalf("remaining sandboxes: %q, want %q", out, sb.ID)
	}
	// rm the last one.
	_, _, err = runCLI(t, "", func() error { return cmdRm([]string{sb.ID}) })
	if err != nil {
		t.Fatal(err)
	}
	out, _, err = runCLI(t, "", func() error { return cmdLs([]string{"-q"}) })
	if err != nil || strings.TrimSpace(out) != "" {
		t.Fatalf("expected empty list, got %q %v", out, err)
	}
}

func TestCLIExec(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	id := createCLI(t, "-e", "CREATED=yes")

	// Exit code propagation and separate stdout/stderr.
	code, out, errOut, err := runExecCLI(t, "", []string{"--shell", "echo out; echo err >&2; exit 7", id})
	if err != nil || code != 7 || out != "out\n" || errOut != "err\n" {
		t.Fatalf("exec exit: code=%d out=%q errOut=%q err=%v", code, out, errOut, err)
	}

	// argv mode after --.
	code, out, errOut, err = runExecCLI(t, "", []string{id, "--", "echo", "hello world"})
	if err != nil || code != 0 || out != "hello world\n" || errOut != "" {
		t.Fatalf("exec argv: code=%d out=%q errOut=%q err=%v", code, out, errOut, err)
	}

	// -e and cwd.
	code, out, _, err = runExecCLI(t, "", []string{"-e", "K=V", "--shell", `printf "%s-%s" "$K" "$CREATED"`, id})
	if err != nil || code != 0 || out != "V-yes" {
		t.Fatalf("exec env: code=%d out=%q err=%v", code, out, err)
	}
	code, out, _, err = runExecCLI(t, "", []string{id, "--", "mkdir", "-p", "sub/dir"})
	if err != nil || code != 0 {
		t.Fatalf("mkdir: code=%d err=%v", code, err)
	}
	code, out, _, err = runExecCLI(t, "", []string{"--cwd", "/sub/dir", "--shell", "pwd", id})
	if err != nil || code != 0 || !strings.HasSuffix(strings.TrimSpace(out), "/sub/dir") {
		t.Fatalf("exec cwd: code=%d out=%q err=%v", code, out, err)
	}

	// Piped stdin via -i.
	code, out, errOut, err = runExecCLI(t, "hello stdin\n", []string{"-i", "--shell", "cat", id})
	if err != nil || code != 0 || out != "hello stdin\n" || errOut != "" {
		t.Fatalf("exec stdin: code=%d out=%q errOut=%q err=%v", code, out, errOut, err)
	}
	// Binary stdin is rejected (the API carries stdin as a JSON string).
	code, _, _, err = runExecCLI(t, string([]byte{0xff, 0xfe}), []string{"-i", "--shell", "cat", id})
	if err == nil || code != 125 || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("binary stdin: code=%d err=%v", code, err)
	}
	// Too much stdin is refused with a clear limit error.
	code, _, _, err = runExecCLI(t, strings.Repeat("a", client.MaxExecRequestBytes+1), []string{"-i", "--shell", "cat", id})
	if err == nil || code != 125 || !strings.Contains(err.Error(), "1 MiB") {
		t.Fatalf("huge stdin: code=%d err=%v", code, err)
	}
	// Just under the stdin read cap still exceeds the JSON body limit once
	// argv/env/JSON overhead is included.
	code, _, _, err = runExecCLI(t, strings.Repeat("a", client.MaxExecRequestBytes-10), []string{"-i", "--shell", "cat", id})
	if err == nil || code != 125 || !strings.Contains(err.Error(), "1 MiB") {
		t.Fatalf("JSON-encoded stdin over limit: code=%d err=%v", code, err)
	}

	// Timeout: server kills the process group, reports the error event, and
	// the CLI exits 124.
	start := time.Now()
	code, _, errOut, err = runExecCLI(t, "", []string{"--timeout", "150ms", "--shell", "sleep 5", id})
	if err != nil || code != 124 || !strings.Contains(errOut, "timed out") {
		t.Fatalf("timeout: code=%d errOut=%q err=%v", code, errOut, err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("timeout took too long: %v", time.Since(start))
	}

	// Ctrl-C cancels the request; the server kills the process group.
	oldIn, oldOut, oldErr := cliIn, cliOut, cliErr
	var ob, eb bytes.Buffer
	cliIn, cliOut, cliErr = strings.NewReader(""), &ob, &eb
	oldSig := execSignalContext
	ctx, cancel := context.WithCancel(context.Background())
	execSignalContext = func() (context.Context, context.CancelFunc) { return ctx, func() {} }
	defer func() {
		cliIn, cliOut, cliErr = oldIn, oldOut, oldErr
		execSignalContext = oldSig
	}()
	done := make(chan struct {
		code int
		err  error
	}, 1)
	go func() {
		c, e := cmdExec([]string{"--shell", "echo $$ > pid.txt; sleep 30 & echo $! > spid.txt; wait", id})
		done <- struct {
			code int
			err  error
		}{c, e}
	}()
	c, err := client.New(client.Config{BaseURL: a.URL, APIKey: a.APIKey})
	if err != nil {
		t.Fatal(err)
	}
	waitForPID := func(file string) int {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			b, err := c.ReadFile(context.Background(), id, file)
			if err == nil {
				if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
					return pid
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		return 0
	}
	pid := waitForPID("pid.txt")
	spid := waitForPID("spid.txt")
	if pid == 0 || spid == 0 {
		cancel()
		t.Fatalf("process did not start: pid=%d spid=%d", pid, spid)
	}
	cancel()
	var res struct {
		code int
		err  error
	}
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("exec did not return after cancellation")
	}
	if res.code != 130 || res.err != nil {
		t.Fatalf("cancelled exec: code=%d err=%v stdout=%q stderr=%q", res.code, res.err, ob.String(), eb.String())
	}
	gone := func(p int) bool {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(p, 0); errors.Is(err, syscall.ESRCH) {
				return true
			}
			time.Sleep(20 * time.Millisecond)
		}
		return false
	}
	if !gone(pid) || !gone(spid) {
		t.Fatalf("process group still alive after cancel: shell %d sleep %d", pid, spid)
	}
}

func TestCLICp(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	id := createCLI(t)

	// Binary file both ways with mode preserved.
	bin := make([]byte, 256)
	for i := range bin {
		bin[i] = byte(i)
	}
	localDir := t.TempDir()
	localBin := filepath.Join(localDir, "bin.dat")
	if err := os.WriteFile(localBin, bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := runCLI(t, "", func() error {
		return cmdCp([]string{localBin, id + ":/work/bin.dat"})
	}); err != nil {
		t.Fatalf("upload file: %v %q", err, stderr)
	}
	c, err := client.New(client.Config{BaseURL: a.URL, APIKey: a.APIKey})
	if err != nil {
		t.Fatal(err)
	}
	remoteBytes, err := c.ReadFile(context.Background(), id, "/work/bin.dat")
	if err != nil || !bytes.Equal(remoteBytes, bin) {
		t.Fatalf("remote binary mismatch: %d bytes err=%v", len(remoteBytes), err)
	}
	entries, err := c.ListFiles(context.Background(), id, "/work")
	if err != nil || len(entries) != 1 || entries[0].Name != "bin.dat" || entries[0].Mode != "-rwxr-xr-x" {
		t.Fatalf("remote listing: %+v %v", entries, err)
	}

	downloaded := filepath.Join(localDir, "downloaded.dat")
	if _, stderr, err := runCLI(t, "", func() error {
		return cmdCp([]string{id + ":/work/bin.dat", downloaded})
	}); err != nil {
		t.Fatalf("download file: %v %q", err, stderr)
	}
	got, err := os.ReadFile(downloaded)
	if err != nil || !bytes.Equal(got, bin) {
		t.Fatalf("downloaded binary mismatch: %v", err)
	}
	st, err := os.Stat(downloaded)
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("downloaded mode: %v %v", st.Mode().Perm(), err)
	}

	// Download to stdout.
	out, _, err := runCLI(t, "", func() error {
		return cmdCp([]string{id + ":/work/bin.dat", "-"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal([]byte(out), bin) {
		t.Fatalf("stdout download mismatch: got %d bytes", len(out))
	}
	// Upload from stdin.
	if _, _, err := runCLI(t, "from stdin\n", func() error {
		return cmdCp([]string{"-", id + ":/stdin.txt"})
	}); err != nil {
		t.Fatalf("upload stdin: %v", err)
	}
	got, err = c.ReadFile(context.Background(), id, "/stdin.txt")
	if err != nil || string(got) != "from stdin\n" {
		t.Fatalf("stdin upload content: %q %v", got, err)
	}

	// Directory without -r is refused with a hint.
	if err := func() error {
		_, _, err := runCLI(t, "", func() error { return cmdCp([]string{id + ":/work", localDir}) })
		return err
	}(); err == nil || !strings.Contains(err.Error(), "use -r") {
		t.Fatalf("remote dir without -r: %v", err)
	}
	if err := func() error {
		_, _, err := runCLI(t, "", func() error { return cmdCp([]string{localDir, id + ":/work"}) })
		return err
	}(); err == nil || !strings.Contains(err.Error(), "use -r") {
		t.Fatalf("local dir without -r: %v", err)
	}

	// Directory tree round trip: empty dirs and symlinks are skipped; file
	// modes survive.
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(filepath.Join(src, "sub", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "top.txt"), []byte("top"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "deep", "run.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "raw.bin"), []byte{0, 255, 1, 2}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(src, "top.txt"), filepath.Join(src, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := runCLI(t, "", func() error {
		return cmdCp([]string{"-r", src, id + ":/tree"})
	}); err != nil {
		t.Fatalf("upload tree: %v %q", err, stderr)
	}
	// Remote tree has files and subdirectories, but no empty dir or symlink.
	top, err := c.ListFiles(context.Background(), id, "/tree")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, e := range top {
		names[e.Name] = true
	}
	if !names["top.txt"] || !names["sub"] || names["empty"] || names["link.txt"] {
		t.Fatalf("remote tree top: %+v", top)
	}

	dst := filepath.Join(t.TempDir(), "copy")
	if _, stderr, err := runCLI(t, "", func() error {
		return cmdCp([]string{"-r", id + ":/tree", dst})
	}); err != nil {
		t.Fatalf("download tree: %v %q", err, stderr)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "top.txt")); err != nil || string(got) != "top" {
		t.Fatalf("top.txt: %q %v", got, err)
	}
	runPath := filepath.Join(dst, "sub", "deep", "run.sh")
	if got, err := os.ReadFile(runPath); err != nil || string(got) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("run.sh: %q %v", got, err)
	}
	if st, err := os.Stat(runPath); err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("run.sh mode: %v %v", st.Mode().Perm(), err)
	}
	rawPath := filepath.Join(dst, "sub", "raw.bin")
	if got, err := os.ReadFile(rawPath); err != nil || !bytes.Equal(got, []byte{0, 255, 1, 2}) {
		t.Fatalf("raw.bin: %v %v", got, err)
	}
	if st, err := os.Stat(rawPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("raw.bin mode: %v %v", st.Mode().Perm(), err)
	}
	if _, err := os.Stat(filepath.Join(dst, "empty")); !os.IsNotExist(err) {
		t.Fatalf("empty dir should not be downloaded: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "link.txt")); !os.IsNotExist(err) {
		t.Fatalf("symlink should not be downloaded: %v", err)
	}

	// Downloading a directory into an existing directory puts it under its
	// remote base name; a trailing slash copies the contents.
	existing := t.TempDir()
	if _, _, err := runCLI(t, "", func() error {
		return cmdCp([]string{"-r", id + ":/tree", existing})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(existing, "tree", "top.txt")); err != nil {
		t.Fatalf("existing dir target: %v", err)
	}
	existing2 := t.TempDir()
	if _, _, err := runCLI(t, "", func() error {
		return cmdCp([]string{"-r", id + ":/tree/", existing2})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(existing2, "top.txt")); err != nil {
		t.Fatalf("trailing slash target: %v", err)
	}
	if _, err := os.Stat(filepath.Join(existing2, "tree")); !os.IsNotExist(err) {
		t.Fatalf("trailing slash should copy contents, got tree/: %v", err)
	}

	// Single file into an existing directory.
	if _, _, err := runCLI(t, "", func() error {
		return cmdCp([]string{id + ":/work/bin.dat", existing})
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(existing, "bin.dat")); err != nil || !bytes.Equal(got, bin) {
		t.Fatalf("file into existing dir: %v", err)
	}

	// Local file into an existing remote directory keeps its base name.
	localName := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(localName, []byte("note"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, "", func() error {
		return cmdCp([]string{localName, id + ":/work"})
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := c.ReadFile(context.Background(), id, "/work/note.txt"); err != nil || string(got) != "note" {
		t.Fatalf("file into remote dir: %q %v", got, err)
	}
}
