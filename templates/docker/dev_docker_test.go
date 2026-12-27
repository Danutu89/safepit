package docker

import (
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
	if checked < 3 { // docker, desktop and navi
		t.Errorf("only %d images with dev-docker found", checked)
	}
}

// COPY keeps the modes of the checkout. From one made with umask 077, a
// directory copied to / closes /usr and /etc to everyone but root.
func TestImagesSetModes(t *testing.T) {
	copies := regexp.MustCompile(`(?m)^COPY (.*)templates/.*$`)
	for _, name := range []string{"coding-agent", "docker", "desktop", "navi"} {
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
