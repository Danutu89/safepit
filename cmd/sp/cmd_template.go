package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/doctor"
	"github.com/Danutu89/safepit/internal/templates"
)

// `sp template pull` installs a template on the server it runs on, from the
// release that this sp is of. Where releases are, and what is trusted of them, is
// the business of cmd_upgrade.go; how files are replaced, of internal/templates.

const (
	templateUsage = "usage: sp template pull <name> [flags] | ls"
	pullUsage     = "usage: sp template pull <name> [--data-dir DIR] [--runtime R] [--replace] [--from FILE|URL --sha256 SUM]"
	// GitHub takes no file of 2 GiB or more.
	maxReleaseTemplate = 2 << 30
	maxOwnTemplate     = 32 << 30
)

// These are variables so tests can replace them.
var (
	pullIsRoot        = func() bool { return os.Geteuid() == 0 }
	pullSelectRuntime = func() (string, error) { return doctor.NewProbe().SelectRuntime("auto") }
	pullArch          = goruntime.GOARCH
)

// notInReleases are the templates that no release has, and why.
var notInReleases = map[string]string{
	"desktop": "has Chrome, VS Code and Claude Code",
	"navi":    "has Chrome and Claude Code",
	"t3os":    "has Chrome and Claude Code",
}

// needFirecracker are the templates that are of no use without it: gVisor has no
// kernel for Docker.
var needFirecracker = map[string]bool{"docker": true, "github-runner": true}

func cmdTemplate(args []string) error {
	if len(args) == 0 {
		return errors.New(templateUsage)
	}
	switch args[0] {
	case "pull":
		return cmdTemplatePull(args[1:])
	case "ls":
		return cmdTemplates(args[1:])
	case "help", "-h", "-help", "--help":
		fmt.Fprintln(cliErr, templateUsage)
		fmt.Fprintln(cliErr, "pull installs a template on this server (sp template pull -h); ls is sp templates.")
		return nil
	}
	return fmt.Errorf("template: unknown command %q; %s", args[0], templateUsage)
}

func cmdTemplatePull(args []string) error {
	fs := cliFlagSet("template pull")
	dataDir := fs.String("data-dir", defaultDataDir(), "the data directory of the server")
	rt := fs.String("runtime", "auto", "what the server runs sandboxes with: auto | firecracker | gvisor")
	replace := fs.Bool("replace", false, "also replace a template that something else installed, or one of gVisor")
	takeOver := fs.Bool("take-over", false, "take over a template that selfhost.sh installed, on a server that selfhost.sh doesn't upgrade, such as one with TLS: "+
		"from then on sp template pull and sp server upgrade upgrade it")
	from := fs.String("from", "", "take the template from this .tar or .tar.gz `file` or https URL, in the place of the release")
	sum := fs.String("sha256", "", "the checksum that the file of --from must have")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, pullUsage)
		fmt.Fprintln(cliErr, "Installs a template on this server, as root, from the release of this sp. The server")
		fmt.Fprintln(cliErr, "goes on, and so do its sandboxes. With several nodes, run it on each.")
		fmt.Fprintln(cliErr, "SAFEPIT_DOWNLOAD_URL names a release directory to use instead of GitHub.")
		cliPrintDefaults(fs)
	}
	name, err := parseOneArg(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if name == "" {
		return errors.New(pullUsage)
	}
	if !templates.ValidName(name) {
		return fmt.Errorf("template pull: %q is not a name of a template: lowercase letters, digits and dashes", name)
	}
	if (*from == "") != (*sum == "") {
		return errors.New("template pull: --from and --sha256 go together: sha256sum prints the checksum of a file")
	}
	if *sum != "" {
		*sum = strings.ToLower(*sum)
		if b, err := hex.DecodeString(*sum); err != nil || len(b) != 32 {
			return errors.New("template pull: --sha256 takes the 64 hexadecimal digits that sha256sum prints")
		}
	}
	// A signal ends it, and removes what was written so far.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	return pullTemplate(ctx, pullRequest{name: name, dataDir: *dataDir, runtime: *rt, replace: *replace, takeOver: *takeOver, from: *from, sum: *sum})
}

type pullRequest struct {
	name, dataDir, runtime string
	replace, takeOver      bool
	from, sum              string
}

// templateSource is where the archive of a template comes from.
type templateSource struct {
	label string // for messages
	file  string
	sum   string
	limit int64
	fetch func(ctx context.Context, w io.Writer) error
}

func pullTemplate(ctx context.Context, req pullRequest) error {
	if why := notInReleases[req.name]; why != "" && req.from == "" {
		return fmt.Errorf("%s %s, which only their makers may distribute, so no release has it. %s", req.name, why, howToBuild(req.name))
	}
	if !pullIsRoot() {
		return errors.New("template pull: run it as root on the server (sudo sp template pull …): the files of a template keep their owners")
	}
	dir, err := templates.Open(req.dataDir)
	if err != nil {
		return err
	}
	defer dir.Close()
	rt, err := pullRuntime(req)
	if err != nil {
		return err
	}
	if rt == templates.GVisor && needFirecracker[req.name] {
		return fmt.Errorf("%s works only with Firecracker, which needs /dev/kvm; this server runs sandboxes with gVisor (--runtime says otherwise)", req.name)
	}
	if err := templates.CheckTools(rt); err != nil {
		return err
	}
	have, err := dir.State(req.name, rt)
	if err != nil {
		return err
	}
	if have.Selfhost {
		if !req.takeOver {
			return fmt.Errorf("%s was installed here by selfhost.sh, which also upgrades it: run that again (docs/INSTALL.md). "+
				"On a server that selfhost.sh doesn't upgrade, such as one with TLS, --take-over gives it to sp template pull", req.name)
		}
		if req.name == "coding-agent" && req.from == "" && !req.replace {
			return errors.New("the coding-agent template that selfhost.sh installed here may have Claude Code and Antigravity CLI, " +
				"which only their makers may distribute, so the one of the release is without them. Nothing was changed; " +
				"to take it over anyway, without them, add --replace")
		}
		req.replace = true // its files are of selfhost.sh, not of sp template pull
	}

	src, err := findTemplate(ctx, req)
	if err != nil {
		return err
	}
	if have.Installed && have.Sum == src.sum {
		fmt.Fprintf(cliOut, "template %s is already up to date\n", req.name)
		if rt == templates.GVisor {
			_, err = dir.Prune(req.name)
		}
		return err
	}
	if have.Installed && !req.replace {
		switch {
		case rt == templates.GVisor:
			return fmt.Errorf("another %s template is installed here. With gVisor, sandboxes made from it that hibernate, and snapshots with memory, "+
				"may not start again once its files change; those that run go on until then. Nothing was changed; to replace it anyway, add --replace", req.name)
		case have.Sum == "":
			return fmt.Errorf("the %s template that is here was not installed by sp template pull, and may have what the new one does not. "+
				"Nothing was changed; to replace it, add --replace", req.name)
		}
	}

	archive, err := dir.NewArchive()
	if err != nil {
		return nothingChanged(err)
	}
	defer archive.Close()
	fmt.Fprintf(cliErr, "downloading %s from %s\n", src.file, src.label)
	if err := src.fetch(ctx, archive); err != nil {
		return nothingChanged(err)
	}
	if got := archive.Sum(); got != src.sum {
		return fmt.Errorf("checksum mismatch for %s: expected %s, got %s; nothing was changed", src.file, src.sum, got)
	}
	// Runs under any umask: the sandboxes' users read these files.
	defer syscall.Umask(syscall.Umask(0o022))
	inUse, err := dir.Install(ctx, archive, templates.Template{
		Name: req.name, Runtime: rt, Arch: pullArch, Sum: src.sum,
		Agent:    func(r io.Reader) error { return checkAgentVersion(r, req.from != "") },
		Progress: func(s string) { fmt.Fprintln(cliErr, s) },
	})
	if err != nil {
		if now, serr := dir.State(req.name, rt); serr == nil && now.Sum == src.sum {
			return err // it says what is left to do
		}
		return nothingChanged(err)
	}
	fmt.Fprintf(cliOut, "installed template %s for %s in %s\n", req.name, rt, filepath.Join(req.dataDir, "templates", req.name))
	if have.Selfhost {
		if err := dir.Disown(req.name, rt); err != nil {
			return fmt.Errorf("the template is installed, but selfhost.sh still counts it as its own: %w", err)
		}
		fmt.Fprintln(cliErr, "From now on sp template pull and sp server upgrade upgrade it, and selfhost.sh leaves it as it is.")
	}
	if have.Installed {
		fmt.Fprintln(cliErr, "New sandboxes start from it. Those that exist keep what they have; sp rebuild <id> gives one the new files.")
	} else {
		fmt.Fprintf(cliErr, "No restart is needed: sp create --template %s\n", req.name)
	}
	if inUse {
		fmt.Fprintln(cliErr, "Sandboxes still run on the old files, which stay on the disk until the next sp template pull after they end.")
	}
	if req.name == "coding-agent" && req.from == "" {
		fmt.Fprintln(cliErr, "It is without Claude Code and Antigravity CLI, which only their makers may distribute; selfhost.sh --coding-agent downloads them from there.")
	}
	return nil
}

func nothingChanged(err error) error {
	if strings.HasSuffix(err.Error(), "nothing was changed") {
		return err
	}
	return fmt.Errorf("%w; nothing was changed", err)
}

// pullRuntime is what the server runs sandboxes with. Each runtime keeps them in
// a directory of its own, which it makes when the server starts.
func pullRuntime(req pullRequest) (string, error) {
	switch req.runtime {
	case templates.Firecracker, templates.GVisor:
		return req.runtime, nil
	case "auto", "":
	default:
		return "", fmt.Errorf("template pull: unknown runtime %q (auto | firecracker | gvisor)", req.runtime)
	}
	is := func(name string) bool {
		st, err := os.Stat(filepath.Join(req.dataDir, name))
		return err == nil && st.IsDir()
	}
	vms, containers := is("vms"), is("containers")
	switch {
	case vms && !containers:
		return templates.Firecracker, nil
	case containers && !vms:
		return templates.GVisor, nil
	}
	rt, err := pullSelectRuntime()
	if err != nil {
		return "", fmt.Errorf("cannot tell what this server runs sandboxes with; say it with --runtime firecracker or --runtime gvisor: %w", err)
	}
	if rt != templates.Firecracker && rt != templates.GVisor {
		return "", fmt.Errorf("the runtime of this machine is %s, which starts sandboxes without the files of a template: run sp template pull on the server", rt)
	}
	return rt, nil
}

func findTemplate(ctx context.Context, req pullRequest) (*templateSource, error) {
	if req.from != "" {
		return ownTemplate(req)
	}
	if os.Getenv("SAFEPIT_DOWNLOAD_URL") == "" && !versionPattern.MatchString(version) {
		return nil, fmt.Errorf("this sp calls itself %q, so no release is its own. %s", version, howToBuild(req.name))
	}
	rel, err := findRelease(ctx, version)
	if err != nil {
		return nil, err
	}
	var sums bytes.Buffer
	if err := rel.fetch(ctx, "SHA256SUMS", &sums, maxSumsBytes); err != nil {
		return nil, err
	}
	file := req.name + "-rootfs-" + pullArch + ".tar.gz"
	sum := findSum(sums.String(), file)
	if sum == "" {
		var has []string
		for _, line := range strings.Split(sums.String(), "\n") {
			if f := strings.Fields(line); len(f) == 2 {
				if name, ok := strings.CutSuffix(strings.TrimPrefix(f[1], "*"), "-rootfs-"+pullArch+".tar.gz"); ok {
					has = append(has, name)
				}
			}
		}
		there := "it has no template for " + pullArch
		if len(has) > 0 {
			slices.Sort(has)
			there = "it has " + strings.Join(has, ", ")
		}
		return nil, fmt.Errorf("%s has no template %s for %s (%s); nothing was changed. %s", rel.name, req.name, pullArch, there, howToBuild(req.name))
	}
	return &templateSource{label: rel.name, file: file, sum: sum, fetch: func(ctx context.Context, w io.Writer) error {
		return rel.fetch(ctx, file, w, maxReleaseTemplate)
	}}, nil
}

// ownTemplate is the file or the URL of --from.
func ownTemplate(req pullRequest) (*templateSource, error) {
	src := &templateSource{sum: req.sum}
	if !strings.Contains(req.from, "://") {
		src.label, src.file = filepath.Dir(req.from), filepath.Base(req.from)
		src.fetch = func(_ context.Context, w io.Writer) error {
			st, err := os.Stat(req.from) // before it is opened: that of a pipe waits
			if err != nil {
				return err
			}
			if !st.Mode().IsRegular() {
				return fmt.Errorf("%s is not a file", req.from)
			}
			f, err := os.Open(req.from)
			if err != nil {
				return err
			}
			defer f.Close()
			return copyLimited(w, f, maxOwnTemplate, src.file)
		}
		return src, nil
	}
	shown, err := checkSource(req.from, "--from")
	if err != nil {
		return nil, err
	}
	src.label, src.file = shown, "the template"
	src.fetch = func(ctx context.Context, w io.Writer) error {
		code, err := download(ctx, req.from, w, maxOwnTemplate)
		if err == nil && code != http.StatusOK {
			err = fmt.Errorf("the server answered with HTTP %d", code)
		}
		if err != nil {
			return fmt.Errorf("failed to download %s: %w", shown, err)
		}
		return nil
	}
	return src, nil
}

// checkAgentVersion fails for a template of another release: its guest-agent and
// this server may not understand each other. It is for the server's operator to
// say that of a file they built.
func checkAgentVersion(r io.Reader, own bool) error {
	b, err := io.ReadAll(io.LimitReader(r, 256<<20))
	if err != nil {
		return err
	}
	if bytes.Contains(b, []byte(version)) {
		return nil
	}
	if own {
		fmt.Fprintf(cliErr, "warning: the guest agent in the template is not that of sp %s; build it from the same version\n", version)
		return nil
	}
	return fmt.Errorf("the template is of another release than this sp, %s", version)
}

// buildable are the templates with a Dockerfile in templates/.
var buildable = map[string]bool{"base": true, "coding-agent": true, "desktop": true, "docker": true, "github-runner": true, "navi": true, "t3os": true}

// howToBuild are the steps for a template that can't be downloaded.
func howToBuild(name string) string {
	if !buildable[name] {
		return "docs: templates/README.md"
	}
	return fmt.Sprintf(`To build it, on a machine with Docker and Go, in a checkout of Safepit %[1]s:
  make rootfs TEMPLATE=%[2]s ARCH=%[3]s FORMAT=tar VERSION=%[1]s
  sha256sum bin/%[2]s-rootfs-%[3]s.tar
Then copy that file to this server and run, with the checksum:
  sp template pull %[2]s --from %[2]s-rootfs-%[3]s.tar --sha256 SUM`, version, name, pullArch)
}
