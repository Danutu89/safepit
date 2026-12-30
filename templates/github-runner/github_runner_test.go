//go:build linux || darwin

// Package githubrunner holds the tests of the template's scripts, with a stand-in
// for the runner. scripts/test-server-runner.sh tries the image with the real one.
package githubrunner

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const secret = "the-key-of-the-runner"

// config is a JIT configuration as GitHub gives it.
func config(t *testing.T, files map[string]string) string {
	t.Helper()
	all := map[string]string{}
	for name, text := range files {
		all[name] = base64.StdEncoding.EncodeToString([]byte(text))
	}
	b, err := json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

type result struct {
	out  string
	code int
	dir  string // of the runner
}

func (r result) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// launch runs github-runner with stdin. What run.sh sees goes to files in dir.
func launch(t *testing.T, stdin, resolv, prepare string, args ...string) result {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("as root it becomes the user runner")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("no jq")
	}
	tmp := t.TempDir()
	r := result{dir: filepath.Join(tmp, "runner")}
	bin := filepath.Join(tmp, "bin")
	for _, d := range []string{r.dir, bin} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string]string{
		filepath.Join(r.dir, "run.sh"): `echo "args:$*" > args; env > env; umask > umask; cat > stdin; echo runs`,
		filepath.Join(bin, "sudo"):     `shift; exec "$@"`,
		filepath.Join(tmp, "prepare"):  prepare,
	} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, "resolv.conf"), []byte(resolv), 0o644); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("sh", append([]string{"rootfs/usr/local/bin/github-runner"}, args...)...)
	c.Stdin = strings.NewReader(stdin)
	c.Env = []string{"HOME=" + tmp, "PATH=" + bin + ":" + os.Getenv("PATH"), "HTTPS_PROXY=http://127.0.0.1:3128", "https_proxy=http://127.0.0.1:3128",
		"GITHUB_RUNNER_DIR=" + r.dir, "GITHUB_RUNNER_PREPARE=" + filepath.Join(tmp, "prepare"), "GITHUB_RUNNER_RESOLV=" + filepath.Join(tmp, "resolv.conf"),
		"GITHUB_RUNNER_MACHINE_ID=" + filepath.Join(r.dir, "machine-id")}
	out, _ := c.CombinedOutput()
	r.out, r.code = string(out), c.ProcessState.ExitCode()
	return r
}

const direct = "nameserver 198.18.0.1\n"

func TestLauncher(t *testing.T) {
	r := launch(t, config(t, map[string]string{".runner": `{"AgentName":"job-1","Ephemeral":"True"}`, ".credentials": `{"Scheme":"OAuth"}`, ".credentials_rsaparams": secret})+"\n",
		direct, `echo prepared >> "$(dirname "$0")/runner/prepared"`)
	if r.code != 0 || r.out != "runs\n" {
		t.Fatalf("%d %q", r.code, r.out)
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(r.read(t, ".runner")), &settings); err != nil || settings["AgentName"] != "job-1" || settings["DisableUpdate"] != true {
		t.Errorf("%v %v", settings, err)
	}
	if r.read(t, ".credentials_rsaparams") != secret || r.read(t, ".credentials") != `{"Scheme":"OAuth"}` {
		t.Error("the files are not those of the configuration")
	}
	for _, name := range []string{".runner", ".credentials", ".credentials_rsaparams"} {
		if st, err := os.Stat(filepath.Join(r.dir, name)); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", name, st.Mode(), err)
		}
	}
	if id := r.read(t, "machine-id"); !regexp.MustCompile(`^[0-9a-f]{32}\n$`).MatchString(id) {
		t.Errorf("machine-id %q", id)
	}
	env := r.read(t, "env")
	if strings.Contains(env, secret) || strings.Contains(env, base64.StdEncoding.EncodeToString([]byte(secret))) || regexp.MustCompile(`(?mi)^https?_proxy=`).MatchString(env) {
		t.Errorf("the environment of the runner:\n%s", env)
	}
	if r.read(t, "args") != "args:\n" || r.read(t, "stdin") != "" || strings.TrimSpace(r.read(t, "umask")) != "0022" || r.read(t, "prepared") != "prepared\n" {
		t.Error("the runner was not started as it should be")
	}
}

// Without the direct way out, the proxy is the only one.
func TestLauncherKeepsTheProxy(t *testing.T) {
	r := launch(t, config(t, map[string]string{".runner": "{}", ".credentials": "{}"}), "# none\n", "echo no kernel for it; exit 1")
	if r.code != 0 || !strings.Contains(r.out, "Docker does not start") || !strings.Contains(r.read(t, "env"), "HTTPS_PROXY=http://127.0.0.1:3128") {
		t.Errorf("%d %q", r.code, r.out)
	}
}

func TestLauncherRefuses(t *testing.T) {
	for name, stdin := range map[string]string{
		"nothing":       "",
		"no base64":     secret + "!",
		"no JSON":       base64.StdEncoding.EncodeToString([]byte(secret)),
		"another":       config(t, map[string]string{"key": secret}),
		"no key":        config(t, map[string]string{".runner": "{}"}),
		"a path":        config(t, map[string]string{".runner": "{}", ".credentials": secret, "../.profile": secret}),
		"no settings":   config(t, map[string]string{".runner": secret, ".credentials": "{}"}),
		"another shape": base64.StdEncoding.EncodeToString([]byte(`{".runner":{},".credentials":"` + secret + `"}`)),
	} {
		r := launch(t, stdin, direct, "true")
		if r.code != 2 || strings.Contains(r.out, secret) || !strings.HasPrefix(r.out, "github-runner: ") {
			t.Errorf("%s: %d %q", name, r.code, r.out)
		}
		if left, _ := os.ReadDir(r.dir); len(left) != 1 {
			t.Errorf("%s: left %v", name, left)
		}
	}
	if r := launch(t, "", direct, "true", secret); r.code != 2 || strings.Contains(r.out, secret) {
		t.Errorf("an argument: %d %q", r.code, r.out)
	}
}

// The script that brings a new version finds all it has to write.
func TestUpdateRunner(t *testing.T) {
	dir := t.TempDir()
	b, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "Dockerfile")
	release := func(version, amd64, arm64 string) string {
		return `{"tag_name":"v` + version + `","assets":[` +
			`{"name":"actions-runner-linux-x64-` + version + `.tar.gz","digest":"sha256:` + amd64 + `"},` +
			`{"name":"actions-runner-linux-arm64-` + version + `.tar.gz","digest":"sha256:` + arm64 + `"}]}`
	}
	x, y := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for name, tc := range map[string]struct {
		release string
		want    string // in the file, "" = it stays as it is
		code    int
	}{
		"a new one":     {release("2.999.0", x, y), "ARG RUNNER_VERSION=2.999.0\nARG RUNNER_SHA256_AMD64=" + x + "\nARG RUNNER_SHA256_ARM64=" + y + "\n", 0},
		"an old one":    {release("2.1.0", x, y), "", 0},
		"no checksum":   {release("2.999.0", x, "null"), "", 1},
		"no version":    {release("2.999.0; rm", x, y), "", 1},
		"not a release": {`{}`, "", 1},
	} {
		if err := os.WriteFile(file, b, 0o644); err != nil {
			t.Fatal(err)
		}
		c := exec.Command("sh", "../../scripts/update-runner.sh", file)
		c.Stdin = strings.NewReader(tc.release)
		out, _ := c.CombinedOutput()
		got, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if c.ProcessState.ExitCode() != tc.code || (tc.want == "") != (string(got) == string(b)) || !strings.Contains(string(got), tc.want) {
			t.Errorf("%s: %d %s", name, c.ProcessState.ExitCode(), out)
		}
	}
}
