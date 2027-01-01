package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	sprelease "github.com/Danutu89/safepit/internal/release"
)

// `sp upgrade` replaces the sp that runs it with a release. The sources and the
// rules are those of scripts/install-cli.sh: the releases on GitHub, or the
// release directory in SAFEPIT_DOWNLOAD_URL.

const maxSumsBytes = 1 << 20

// These are variables so tests can replace them.
var (
	upgradeRepo                        = "https://github.com/Danutu89/safepit"
	upgradeTransport http.RoundTripper = newUpgradeTransport()
	upgradeUnitDirs                    = []string{"/etc/systemd/system", "/run/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"}
	upgradeExe                         = os.Executable
	maxBinaryBytes   int64             = 512 << 20
)

func newUpgradeTransport() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = time.Minute
	// The checksum is that of the bytes as the server has them.
	t.DisableCompression = true
	return t
}

func cmdUpgrade(args []string) error {
	fs := cliFlagSet("upgrade")
	check := fs.Bool("check", false, "only say whether there is another version, change nothing")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp upgrade [--check] [version]")
		fmt.Fprintln(cliErr, "Replaces this sp with the latest release, or with the given one, like v0.2.0.")
		fmt.Fprintln(cliErr, "SAFEPIT_DOWNLOAD_URL names a release directory to use instead of GitHub.")
		cliPrintDefaults(fs)
	}
	want, err := parseOneArg(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if want == "latest" {
		want = ""
	}
	if want != "" {
		want = strings.TrimPrefix(want, "v")
		if !versionPattern.MatchString(want) {
			return errors.New("upgrade: the version must look like v1.2.3 or v1.2.3-rc1")
		}
	}
	// A signal ends the download and removes what was written so far.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	return upgrade(ctx, want, *check)
}

// upgrade installs the release want, or the latest one if it is empty.
func upgrade(ctx context.Context, want string, check bool) error {
	// The file itself: a symlink to it stays as it is.
	exe, err := upgradeExe()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return fmt.Errorf("cannot find the file of this sp: %w", err)
	}
	if !check {
		if err := refuseServerBinary(exe); err != nil {
			return err
		}
	}
	src, err := findRelease(ctx, want)
	if err != nil {
		return err
	}
	if src.version != "" {
		done, err := compareWithInstalled(src.version, want)
		if done || err != nil {
			return err
		}
	}

	name := "safepit-" + runtime.GOOS + "-" + runtime.GOARCH
	var sums bytes.Buffer
	if err := src.fetch(ctx, "SHA256SUMS", &sums, maxSumsBytes); err != nil {
		return err
	}
	if err := checkSignature(ctx, src, sums.Bytes(), releaseKeys()); err != nil {
		return err
	}
	sum := findSum(sums.String(), name)
	if sum == "" {
		return fmt.Errorf("%s has no %s (it is not in SHA256SUMS); nothing was changed", src.name, name)
	}
	if src.version == "" {
		// A release directory does not say its version; the checksum tells
		// whether its sp is this one.
		same, err := hasSum(exe, sum)
		if err != nil {
			return err
		}
		if same && want != "" && want != version {
			return fmt.Errorf("%s holds sp %s, not %s; nothing was changed", src.name, version, want)
		}
		if same {
			fmt.Fprintf(cliOut, "sp %s is already up to date\n", version)
			return nil
		}
	}
	if check {
		found := src.name + " has another build of sp"
		if src.version != "" {
			found = "sp " + src.version + " is available"
		}
		fmt.Fprintf(cliOut, "%s, this is %s; to install it: sp upgrade%s\n", found, version, argOf(want))
		return nil
	}
	got, err := replaceBinary(ctx, src, name, sum, exe, want)
	if err != nil {
		return err
	}
	if got == version {
		fmt.Fprintf(cliOut, "replaced %s with another build of sp %s\n", exe, got)
	} else {
		fmt.Fprintf(cliOut, "upgraded %s: %s -> %s\n", exe, version, got)
	}
	updateSkills(ctx, exe)
	return nil
}

// updateSkills has the new sp write its skill where this one or an earlier one did:
// only that one has the new text. sp is upgraded whether that works or not.
func updateSkills(ctx context.Context, exe string) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	said, err := exec.CommandContext(ctx, exe, "skills", "update").CombinedOutput()
	if err != nil { // an older one doesn't know of this, for one
		fmt.Fprintln(cliErr, "the skill of your coding agents is as it was; to write that of this sp: sp skills install")
		return
	}
	for line := range strings.Lines(string(said)) {
		fmt.Fprintln(cliErr, sanitizeCell(strings.TrimRight(line, "\n")))
	}
}

func argOf(want string) string {
	if want == "" {
		return ""
	}
	return " v" + want
}

// compareWithInstalled says, and reports as done, when there is nothing to do
// for the release found. Only a version asked for by name may be older than
// this one.
func compareWithInstalled(found, want string) (done bool, err error) {
	switch {
	case found == version:
		fmt.Fprintf(cliOut, "sp %s is already up to date\n", version)
		return true, nil
	case want != "":
		return false, nil
	case !versionPattern.MatchString(version):
		return true, fmt.Errorf("this sp calls itself %q, which cannot be compared with the latest release; to install that one: sp upgrade v%s", version, found)
	case compareVersions(found, version) < 0:
		fmt.Fprintf(cliOut, "sp %s is newer than the latest release, %s; nothing was changed. To go back to it: sp upgrade v%s\n", version, found, found)
		return true, nil
	}
	return false, nil
}

// replaceBinary downloads name next to exe, checks it, and renames it over exe.
// Until the rename exe is not touched, and a failure leaves no file behind.
func replaceBinary(ctx context.Context, src *releaseSource, name, sum, exe, want string) (got string, err error) {
	old, err := os.Stat(exe)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(exe)
	f, err := os.CreateTemp(dir, ".sp-upgrade-*")
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) {
		return "", fmt.Errorf("cannot write to %s: run sp upgrade as a user who can, or install sp in your home directory with install-cli.sh", dir)
	}
	if err != nil {
		return "", err
	}
	staged := f.Name()
	defer func() {
		f.Close()
		if err != nil {
			os.Remove(staged)
		}
	}()
	fmt.Fprintf(cliErr, "downloading %s from %s\n", name, src.name)
	h := sha256.New()
	if err := src.fetch(ctx, name, io.MultiWriter(f, h), maxBinaryBytes); err != nil {
		return "", err
	}
	if s := hex.EncodeToString(h.Sum(nil)); s != sum {
		return "", fmt.Errorf("checksum mismatch for %s: expected %s, got %s; nothing was changed", name, sum, s)
	}
	if err := errors.Join(f.Chmod(old.Mode().Perm()), f.Sync(), f.Close()); err != nil {
		return "", err
	}
	got, err = versionOf(ctx, staged)
	if err != nil {
		return "", fmt.Errorf("the downloaded %s does not run here: %w; nothing was changed", name, err)
	}
	if expected := cmp.Or(src.version, want); expected != "" && got != expected {
		return "", fmt.Errorf("the downloaded %s says it is %q, not %s; nothing was changed", name, got, expected)
	}
	if want == "" && src.version == "" {
		if !versionPattern.MatchString(got) || !versionPattern.MatchString(version) {
			return "", fmt.Errorf("%s has sp %q, which cannot be compared with this one, %q; nothing was changed", src.name, got, version)
		}
		if compareVersions(got, version) < 0 {
			return "", fmt.Errorf("%s has sp %s, older than this one, %s; nothing was changed. To install it anyway: sp upgrade v%s", src.name, got, version, got)
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return got, os.Rename(staged, exe)
}

// versionOf runs a binary, which must answer as `sp version` does.
func versionOf(ctx context.Context, path string) (string, error) {
	// macOS checks a new binary the first time it runs.
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").Output()
	if err != nil {
		return "", err
	}
	v, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "safepit ")
	if !ok {
		return "", errors.New("it does not answer `version` like sp")
	}
	return v, nil
}

// refuseServerBinary fails when a systemd unit of a Safepit server runs exe.
func refuseServerBinary(exe string) error {
	for _, dir := range upgradeUnitDirs {
		var files []string
		for _, p := range []string{"safepit-*.service", "safepit-*.service.d/*.conf"} {
			m, _ := filepath.Glob(filepath.Join(dir, p))
			files = append(files, m...)
		}
		for _, file := range files {
			b, err := os.ReadFile(file)
			if errors.Is(err, fs.ErrNotExist) {
				continue // a link to a unit that is gone
			}
			if err != nil {
				return fmt.Errorf("cannot tell whether a Safepit server runs this sp: %w", err)
			}
			for _, line := range strings.Split(string(b), "\n") {
				cmd, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart=")
				fields := strings.Fields(cmd)
				if !ok || len(fields) == 0 {
					continue
				}
				// The prefixes systemd allows before the path.
				p, err := filepath.EvalSymlinks(strings.Trim(strings.TrimLeft(fields[0], "-@:+!|"), `"'`))
				if err == nil && p == exe {
					return fmt.Errorf("%s is run by %s, a Safepit server: upgrade it with sudo sp server upgrade, which hands its sandboxes over to the new version (docs/INSTALL.md)", exe, filepath.Base(file))
				}
			}
		}
	}
	return nil
}

// --- where a release comes from ----------------------------------------------

type releaseSource struct {
	name    string // for messages
	version string // empty for a release directory: only its sp knows
	// local is a directory on this machine.
	local bool
	// fetch fails with an error that is fs.ErrNotExist for a file that is not there.
	fetch func(ctx context.Context, name string, w io.Writer, limit int64) error
}

// notFound is a file that the release does not have.
type notFound string

func (e notFound) Error() string      { return string(e) }
func (notFound) Is(target error) bool { return target == fs.ErrNotExist }

// checkSignature applies the rule of internal/release to the checksums of src.
// A directory on this machine without a signature is the operator's own build:
// whoever can write there as root can replace sp itself.
func checkSignature(ctx context.Context, src *releaseSource, sums []byte, keys []ed25519.PublicKey) error {
	if len(keys) == 0 {
		fmt.Fprintln(cliErr, noReleaseKey)
		return nil
	}
	var sig bytes.Buffer
	err := src.fetch(ctx, sprelease.SigFile, &sig, sprelease.MaxSig)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	if missing && src.local {
		fmt.Fprintf(cliErr, "the SHA256SUMS of %s is not signed: taken as a build of your own\n", src.name)
		return nil
	}
	if _, err := sprelease.Check(keys, sums, sig.Bytes(), !missing); err != nil {
		if errors.Is(err, sprelease.ErrUnsigned) {
			return fmt.Errorf("%s is not signed, and this sp takes only releases signed with a release key; nothing was changed", src.name)
		}
		return fmt.Errorf("%s: %w; nothing was changed", src.name, err)
	}
	return nil
}

func findRelease(ctx context.Context, want string) (*releaseSource, error) {
	if dir := os.Getenv("SAFEPIT_DOWNLOAD_URL"); dir != "" {
		return releaseDirectory(dir)
	}
	return gitHubRelease(ctx, want)
}

// gitHubRelease is the release want of upgradeRepo, or the one GitHub calls the
// latest. The tag is asked for once and all the files are taken from it: a
// release published in the meantime cannot mix two versions.
func gitHubRelease(ctx context.Context, want string) (*releaseSource, error) {
	if want == "" {
		var err error
		if want, err = latestVersion(ctx); err != nil {
			return nil, err
		}
	}
	name := "release v" + want
	return &releaseSource{name: name, version: want, fetch: func(ctx context.Context, file string, w io.Writer, limit int64) error {
		code, err := download(ctx, upgradeRepo+"/releases/download/v"+want+"/"+file, w, limit)
		switch {
		case err != nil:
			return fmt.Errorf("failed to download %s of %s: %w", file, name, err)
		case code == http.StatusNotFound && file == "SHA256SUMS":
			return notFound(fmt.Sprintf("there is no %s with a SHA256SUMS at %s, or that is not public; nothing was changed", name, upgradeRepo))
		case code == http.StatusNotFound:
			return notFound(fmt.Sprintf("there is no %s of %s at %s; nothing was changed", file, name, upgradeRepo))
		case code != http.StatusOK:
			return fmt.Errorf("GitHub answered with HTTP %d for %s of %s; try again later", code, file, name)
		}
		return nil
	}}, nil
}

// latestVersion reads the version from the address that /releases/latest leads
// to. The API would say it too, but only 60 times an hour for one IP address.
func latestVersion(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upgradeRepo+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "sp/"+version)
	c := &http.Client{Transport: upgradeTransport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if err := httpsRedirect(req, via); err != nil {
			return err
		}
		// Other redirects are those of a repository that was renamed.
		if strings.Contains(req.URL.Path, "/releases/tag/") || strings.HasSuffix(req.URL.Path, "/releases") {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	resp, err := c.Do(req)
	if err != nil {
		return "", fmt.Errorf("cannot find the latest release: %w", withoutURL(err))
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("%s was not found: the repository does not exist, or it is not public", upgradeRepo)
	}
	to, err := resp.Location()
	if err != nil {
		return "", fmt.Errorf("cannot find the latest release: GitHub answered with HTTP %d; try again later", resp.StatusCode)
	}
	if strings.HasSuffix(to.Path, "/releases") {
		return "", fmt.Errorf("%s has no final release yet; a prerelease is installed by its version: sp upgrade v1.2.3-rc1", upgradeRepo)
	}
	_, tag, _ := strings.Cut(to.Path, "/releases/tag/v")
	if !versionPattern.MatchString(tag) {
		return "", errors.New("cannot find the latest release: its tag is not a version like v1.2.3")
	}
	return tag, nil
}

var urlPattern = regexp.MustCompile(`^[A-Za-z0-9._~:/?#@&=+,;%!*()\[\]-]+$`)

// releaseDirectory takes SAFEPIT_DOWNLOAD_URL by the rules of install.sh. The
// errors do not repeat it: it may hold a password.
func releaseDirectory(base string) (*releaseSource, error) {
	base = strings.TrimRight(base, "/")
	if path, ok := strings.CutPrefix(base, "file://"); ok {
		if !filepath.IsAbs(path) {
			return nil, errors.New("SAFEPIT_DOWNLOAD_URL: a local release directory is file:// and an absolute path (file:///srv/safepit)")
		}
		return &releaseSource{name: base, local: true, fetch: func(_ context.Context, name string, w io.Writer, limit int64) error {
			f, err := os.Open(filepath.Join(path, name))
			if err != nil {
				return err
			}
			defer f.Close()
			return copyLimited(w, f, limit, name)
		}}, nil
	}
	shown, err := checkSource(base, "SAFEPIT_DOWNLOAD_URL")
	if err != nil {
		return nil, err
	}
	return &releaseSource{name: shown, fetch: func(ctx context.Context, name string, w io.Writer, limit int64) error {
		code, err := download(ctx, base+"/"+name, w, limit)
		if err == nil && code == http.StatusNotFound {
			return notFound(fmt.Sprintf("failed to download %s/%s: the server answered with HTTP 404", shown, name))
		}
		if err == nil && code != http.StatusOK {
			err = fmt.Errorf("the server answered with HTTP %d", code)
		}
		if err != nil {
			return fmt.Errorf("failed to download %s/%s: %w", shown, name, err)
		}
		return nil
	}}, nil
}

// checkSource refuses a URL that nothing should be downloaded from, and returns
// what messages may show of it. Its errors name it by what the user set.
func checkSource(raw, what string) (shown string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || !urlPattern.MatchString(raw) {
		return "", fmt.Errorf("%s is not a URL that can be used", what)
	}
	loopback := u.User == nil && slices.Contains([]string{"127.0.0.1", "localhost", "::1"}, u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return "", fmt.Errorf("%s must use https:// (plain http is only accepted for loopback tests)", what)
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String(), nil
}

// download writes the body of a 200 answer to w, and returns the status of any
// other. Files are often on another host than their address, always on https.
func download(ctx context.Context, rawURL string, w io.Writer, limit int64) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, errors.New("the URL cannot be used")
	}
	req.Header.Set("User-Agent", "sp/"+version)
	resp, err := (&http.Client{Transport: upgradeTransport, CheckRedirect: httpsRedirect}).Do(req)
	if err != nil {
		return 0, withoutURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, copyLimited(w, resp.Body, limit, "the file")
}

func httpsRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 5 {
		return errors.New("too many redirects")
	}
	if req.URL.Scheme != "https" {
		return errors.New("refused a redirect to an address that is not https")
	}
	return nil
}

// withoutURL leaves out the URL that net/http adds: a password or a signature
// may be in it.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func copyLimited(w io.Writer, r io.Reader, limit int64, what string) error {
	n, err := io.Copy(w, io.LimitReader(r, limit+1))
	if err == nil && n > limit {
		err = fmt.Errorf("%s is larger than %d MiB", what, limit>>20)
	}
	return err
}

// findSum returns the checksum of name in the output of sha256sum, or "".
func findSum(sums, name string) string {
	for _, line := range strings.Split(sums, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			return strings.ToLower(f[0])
		}
	}
	return ""
}

func hasSum(path, sum string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == sum, nil
}

// --- versions ----------------------------------------------------------------

// versionPattern is what app-config.json accepts as a release tag, without the v.
var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

var versionRuns = regexp.MustCompile(`[0-9]+|[^0-9]+`)

// compareVersions orders two versions that match versionPattern as semver
// does: a prerelease comes before its release. In one respect it does better:
// numbers inside an identifier count as numbers, so rc2 comes before rc10.
func compareVersions(a, b string) int {
	coreA, preA, _ := strings.Cut(a, "-")
	coreB, preB, _ := strings.Cut(b, "-")
	if c := compareIdentifiers(coreA, coreB); c != 0 {
		return c
	}
	switch {
	case preA == preB:
		return 0
	case preA == "":
		return 1
	case preB == "":
		return -1
	}
	return compareIdentifiers(preA, preB)
}

func compareIdentifiers(a, b string) int {
	return slices.CompareFunc(strings.Split(a, "."), strings.Split(b, "."), func(a, b string) int {
		return slices.CompareFunc(versionRuns.FindAllString(a, -1), versionRuns.FindAllString(b, -1), compareRuns)
	})
}

func compareRuns(a, b string) int {
	if isDigit(a[0]) && isDigit(b[0]) {
		a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
		if len(a) != len(b) {
			return len(a) - len(b)
		}
	}
	return strings.Compare(a, b)
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }
