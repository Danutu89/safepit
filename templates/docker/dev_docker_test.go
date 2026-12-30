package docker

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// dev-docker gives containers the egress proxy through socat. An image with
// dev-docker and without socat has a Docker whose containers can't reach anything.
func TestImagesWithDevDockerHaveSocat(t *testing.T) {
	files, err := filepath.Glob("../*/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	socat := regexp.MustCompile(`(?m)^\s+socat \\$`)
	checked := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), " templates/docker/rootfs/ /\n") {
			continue
		}
		checked++
		if !socat.Match(b) {
			t.Errorf("%s has dev-docker, but doesn't install socat", f)
		}
	}
	if checked < 4 { // docker, desktop, github-runner and navi
		t.Errorf("only %d images with dev-docker found", checked)
	}
}

// COPY keeps the modes of the checkout. From one made with umask 077, a
// directory copied to / closes /usr and /etc to everyone but root.
func TestImagesSetModes(t *testing.T) {
	copies := regexp.MustCompile(`(?m)^COPY (.*)templates/.*$`)
	for _, name := range []string{"coding-agent", "docker", "desktop", "github-runner", "navi"} {
		b, err := os.ReadFile("../" + name + "/Dockerfile")
		if err != nil {
			t.Fatal(err)
		}
		lines := copies.FindAllStringSubmatch(string(b), -1)
		if len(lines) == 0 {
			t.Errorf("%s: no COPY of templates found", name)
		}
		for _, l := range lines {
			if !strings.Contains(l[1], "--chmod=") {
				t.Errorf("%s: no --chmod: %s", name, l[0])
			}
			// Docker 28 reads X after = as nothing: directories lose their x.
			if regexp.MustCompile(`--chmod=\S*=[rwx]*X`).MatchString(l[1]) {
				t.Errorf("%s: X after = in --chmod: %s", name, l[0])
			}
		}
	}
}

// Without socat, start says so before it starts anything.
func TestStartNeedsSocat(t *testing.T) {
	bin := t.TempDir()
	for name, body := range map[string]string{
		"id":     "echo 0",
		"grep":   "exit 0", // the kernel has what Docker needs
		"pgrep":  "exit 1",
		"docker": "exit 1",
		"setsid": `echo "started: $*" >&2; exit 9`,
		"seq":    "echo 1",
		"sleep":  "exit 0",
		"tail":   "exit 0",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script, err := os.ReadFile("rootfs/usr/local/bin/dev-docker")
	if err != nil {
		t.Fatal(err)
	}
	// This machine may have no cgroup v2, and its log isn't the test's.
	text := strings.ReplaceAll(string(script), "/sys/fs/cgroup/cgroup.controllers", filepath.Join(bin, "id"))
	text = strings.ReplaceAll(text, "/var/log/dockerd.log", filepath.Join(bin, "log"))
	cmd := exec.Command("/bin/sh", "-c", text, "dev-docker", "start")
	cmd.Env = []string{"PATH=" + bin}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "socat") || strings.Contains(string(out), "started:") {
		t.Errorf("start without socat: %v\n%s", err, out)
	}
	if log, _ := os.ReadFile(filepath.Join(bin, "log")); len(log) != 0 {
		t.Errorf("it started something: %s", log)
	}
}

// What builds leave behind would otherwise grow with the disk of the sandbox.
// The name is Docker 29's. A daemon says nothing about one that it doesn't know
// inside "gc", and the older defaultKeepStorage is no upper limit in it.
func TestBuildCacheIsLimited(t *testing.T) {
	b, err := os.ReadFile("rootfs/etc/docker/daemon.json")
	if err != nil {
		t.Fatal(err)
	}
	var conf struct {
		Builder struct {
			GC map[string]any `json:"gc"`
		} `json:"builder"`
	}
	if err := json.Unmarshal(b, &conf); err != nil {
		t.Fatal(err)
	}
	if gc := conf.Builder.GC; len(gc) != 2 || gc["enabled"] != true || gc["defaultMaxUsedSpace"] != "5GB" {
		t.Errorf("builder.gc: %v", gc)
	}
}

// Every start cuts a log that grew large, and leaves its end.
func TestStartCutsALargeLog(t *testing.T) {
	bin := t.TempDir()
	for name, body := range map[string]string{
		"id": "echo 0", "grep": "exit 0", "socat": "exit 0", "docker": "exit 0", "pgrep": "echo 1",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script, err := os.ReadFile("rootfs/usr/local/bin/dev-docker")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(bin, "log")
	text := strings.ReplaceAll(string(script), "/sys/fs/cgroup/cgroup.controllers", filepath.Join(bin, "id"))
	text = strings.ReplaceAll(text, "/var/log/dockerd.log", log)
	for size, want := range map[int]int{100: 100, 10 << 20: 10 << 20, 10<<20 + 1: 1 << 20, 30 << 20: 1 << 20} {
		if err := os.WriteFile(log, append(make([]byte, size-4), "end\n"...), 0o600); err != nil {
			t.Fatal(err)
		}
		// dockerd has it open to append, and goes on in the same file.
		daemon, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-c", text, "dev-docker", "start")
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("start: %v\n%s", err, out)
		}
		daemon.WriteString("more\n")
		daemon.Close()
		got, err := os.ReadFile(log)
		if err != nil || len(got) != want+5 || !strings.HasSuffix(string(got), "end\nmore\n") {
			t.Errorf("a log of %d bytes has %d after a start, want %d and its end (%v)", size, len(got), want+5, err)
		}
	}
}
