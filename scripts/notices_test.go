package scripts

import (
	"bytes"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var updateNotices = flag.Bool("update-notices", false, "write THIRD_PARTY_NOTICES (make notices)")

const noticesFile = "../THIRD_PARTY_NOTICES"

// What a release ships (the targets release and build-guest of the Makefile).
var shipped = map[string][]string{
	"linux/amd64":  {"../cmd/sp", "../cmd/guest-agent"},
	"linux/arm64":  {"../cmd/sp", "../cmd/guest-agent"},
	"darwin/amd64": {"../cmd/sp"},
	"darwin/arm64": {"../cmd/sp"},
}

// The names of licence texts, next to a package or above it in its module. Wide
// on purpose: a text too many does no harm.
var licenceFile = regexp.MustCompile(`(?i)licen[cs]e|copying|copyright|notice|patents`)

var sourceFile = regexp.MustCompile(`\.(go|s|c|h)$`)

type module struct {
	name string // path and version
	dir  string
	dirs map[string]bool // of the linked packages, and up to the module's own
}

// linkedModules asks Go what is linked into the programs of a release.
func linkedModules(t *testing.T) map[string]*module {
	t.Helper()
	modules := map[string]*module{}
	const format = `{{with .Module}}{{if .Main}}main{{else}}{{.Path}} {{.Version}}{{end}}|{{.Dir}}|{{$.Dir}}{{end}}`
	for platform, programs := range shipped {
		system, arch, _ := strings.Cut(platform, "/")
		cmd := exec.Command("go", append([]string{"list", "-deps", "-f", format}, programs...)...)
		cmd.Env = append(os.Environ(), "GOOS="+system, "GOARCH="+arch, "CGO_ENABLED=0")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list for %s: %v\n%s", platform, err, stderr.String())
		}
		for _, line := range strings.Fields(strings.ReplaceAll(string(out), " ", "@")) {
			part := strings.Split(line, "|")
			if len(part) != 3 {
				t.Fatalf("go list says %q", line)
			}
			if part[0] == "main" {
				// Go keeps the result of a test until a file it read changes:
				// read the directories whose imports decide this one.
				if _, err := os.ReadDir(part[2]); err != nil {
					t.Fatal(err)
				}
				continue
			}
			m := modules[part[0]]
			if m == nil {
				m = &module{name: strings.Replace(part[0], "@", " ", 1), dir: part[1], dirs: map[string]bool{}}
				modules[part[0]] = m
			}
			for dir := part[2]; ; dir = filepath.Dir(dir) {
				m.dirs[dir] = true
				if dir == m.dir {
					break
				}
				if !strings.HasPrefix(dir, m.dir) {
					t.Fatalf("%s is not in %s", part[2], m.dir)
				}
			}
		}
	}
	return modules
}

// licences returns the licence texts of a module, one after another.
func (m *module) licences(t *testing.T) string {
	t.Helper()
	var text strings.Builder
	found := false
	for _, dir := range slices.Sorted(maps.Keys(m.dirs)) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !licenceFile.MatchString(entry.Name()) || sourceFile.MatchString(entry.Name()) ||
				entry.Name() == "LICENSE-LOGO" { // of a picture in the README of modernc.org/memory
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			name, _ := filepath.Rel(m.dir, filepath.Join(dir, entry.Name()))
			fmt.Fprintf(&text, "--- %s ---\n\n%s\n\n", filepath.ToSlash(name), tidy(data))
			found = found || !strings.EqualFold(entry.Name(), "PATENTS")
		}
	}
	if !found {
		t.Fatalf("%s has no licence text: read its terms before linking it", m.name)
	}
	return text.String()
}

func tidy(data []byte) string {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

// notices is the whole file. Modules with the same texts share one copy.
func notices(t *testing.T) string {
	t.Helper()
	modules := linkedModules(t)
	users := map[string][]string{}
	goText := ""
	for _, m := range modules {
		text := m.licences(t)
		users[text] = append(users[text], m.name)
		if strings.HasPrefix(m.name, "golang.org/x/sys ") {
			goText = text
		}
	}
	// The Go project uses the same texts for the standard library, and this
	// module is always at hand; TestGoLicence compares them.
	if goText == "" {
		t.Fatal("golang.org/x/sys is not linked any more: take the licence of Go from elsewhere")
	}
	users[goText] = append(users[goText], "The Go standard library and runtime")

	// Not a module: scripts/build-init.sh links it into the init of the VMs.
	musl, err := os.ReadFile("../cmd/guest-init/COPYRIGHT.musl")
	if err != nil {
		t.Fatal(err)
	}
	users[tidy(musl)+"\n"] = []string{"musl (in safepit-init)"}

	groups := map[string]string{}
	for text, names := range users {
		slices.Sort(names)
		groups[strings.Join(names, "\n")] = text
	}
	var out strings.Builder
	out.WriteString(`Third-party software in Safepit

The programs sp, guest-agent and safepit-init contain the software below, each
part under its own licence. Safepit itself is under the Apache License 2.0, in LICENSE.

Written by "make notices"; a test compares it with what is linked.
`)
	for _, names := range slices.Sorted(maps.Keys(groups)) {
		fmt.Fprintf(&out, "\n%s\n%s\n%s\n\n%s", strings.Repeat("=", 80), names, strings.Repeat("=", 80), groups[names])
	}
	return strings.TrimRight(out.String(), "\n") + "\n"
}

func TestThirdPartyNotices(t *testing.T) {
	want := notices(t)
	if *updateNotices {
		if err := os.WriteFile(noticesFile, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(noticesFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) == want {
		return
	}
	for _, m := range linkedModules(t) {
		if !strings.Contains(string(got), "\n"+m.name+"\n") {
			t.Errorf("THIRD_PARTY_NOTICES does not have %s", m.name)
		}
	}
	t.Error("THIRD_PARTY_NOTICES is not what is linked now: run make notices and read the difference")
}

func TestGoLicence(t *testing.T) {
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	root := strings.TrimSpace(string(out))
	got, err := os.ReadFile(noticesFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"LICENSE", "PATENTS"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if os.IsNotExist(err) { // Homebrew has it one directory up
			data, err = os.ReadFile(filepath.Join(filepath.Dir(root), name))
		}
		if os.IsNotExist(err) {
			t.Logf("this Go has no %s to compare", name)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), tidy(data)) {
			t.Errorf("THIRD_PARTY_NOTICES does not have the %s of %s", name, root)
		}
	}
}
