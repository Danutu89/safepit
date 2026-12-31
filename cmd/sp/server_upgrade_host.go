package main

import (
	"archive/tar"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
	"golang.org/x/sys/unix"
)

// systemdHost is serverHost on a machine with systemd.
type systemdHost struct{}

func systemctl(ctx context.Context, args ...string) (string, error) {
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, "systemctl", args...)
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err != nil {
		return out.String(), fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(lastLines(out.String(), 5)))
	}
	return out.String(), nil
}

func (systemdHost) Active(ctx context.Context, unit string) bool {
	_, err := systemctl(ctx, "is-active", "--quiet", unit)
	return err == nil
}

func (systemdHost) Instances(ctx context.Context) ([]int, error) {
	out, err := systemctl(ctx, "list-units", "--plain", "--no-legend", "--state=active", "safepit-gateway@*.service")
	if err != nil {
		return nil, err
	}
	var n []int
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		s := strings.TrimSuffix(strings.TrimPrefix(f[0], "safepit-gateway@"), ".service")
		if i, err := strconv.Atoi(s); err == nil && i > 0 {
			n = append(n, i)
		}
	}
	return n, nil
}

func (systemdHost) CanReload(ctx context.Context, unit string) bool {
	out, err := systemctl(ctx, "show", "-p", "CanReload", "--value", unit)
	return err == nil && strings.TrimSpace(out) == "yes"
}

// Status asks the running process, through the sp of this machine.
func (systemdHost) Status(ctx context.Context, unit, dataDir string) (*serverStatus, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := []string{"server", "status", "--json", "--data-dir", dataDir}
	if n, ok := strings.CutPrefix(strings.TrimSuffix(unit, ".service"), "safepit-gateway@"); ok {
		args = append(args, "--instance", "gateway-"+n) // as in its unit
	}
	out, err := exec.CommandContext(ctx, exe, args...).Output()
	if err != nil {
		return nil, errNoLink
	}
	var st serverStatus
	if err := json.Unmarshal(out, &st); err != nil || st.Version == "" {
		return nil, errNoLink
	}
	return &st, nil
}

func (systemdHost) Handover(ctx context.Context, unit string) error {
	since := time.Now()
	_, err := systemctl(ctx, "reload", unit)
	if err == nil || ctx.Err() != nil {
		return err
	}
	// systemd only says that the job failed; the command said why.
	out, _ := exec.CommandContext(ctx, "journalctl", "-u", unit, "-o", "cat", "--no-pager", "--since", fmt.Sprintf("@%d", since.Unix())).Output()
	lines := strings.Split(string(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if why, ok := strings.CutPrefix(lines[i], "sp: "); ok {
			return errors.New(strings.TrimSuffix(why, "."))
		}
	}
	return err
}

func (h systemdHost) Restart(ctx context.Context, unit string) error {
	if _, err := systemctl(ctx, "restart", unit); err != nil {
		return err
	}
	// The units restart after 2 s: three looks a second apart see a gap.
	for range 3 {
		if err := sleepCtx(ctx, time.Second); err != nil {
			return err
		}
		if !h.Active(ctx, unit) {
			return fmt.Errorf("%s does not stay up", unit)
		}
	}
	return nil
}

func (systemdHost) Start(ctx context.Context, unit string) error {
	_, err := systemctl(ctx, "start", unit)
	return err
}

// Stop waits for the unit to end, which for a gateway is after it drained.
func (systemdHost) Stop(ctx context.Context, unit string) error {
	_, err := systemctl(ctx, "stop", unit)
	return err
}

func (systemdHost) Enable(ctx context.Context, unit string, on bool) error {
	verb := "enable"
	if !on {
		verb = "disable"
	}
	_, err := systemctl(ctx, verb, "--quiet", unit)
	return err
}

func (systemdHost) DaemonReload(ctx context.Context) error {
	_, err := systemctl(ctx, "daemon-reload")
	return err
}

func (systemdHost) Program(ctx context.Context, unit string) (string, error) {
	out, err := systemctl(ctx, "show", "-p", "MainPID", "--value", unit)
	if err != nil {
		return "", err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || pid <= 0 {
		return "", fmt.Errorf("%s has no main process", unit)
	}
	exe := fmt.Sprintf("/proc/%d/exe", pid)
	p, err := os.Readlink(exe)
	if strings.HasSuffix(p, " (deleted)") {
		// Replaced since it started: the path has another program now, and the
		// one that runs is still there through /proc.
		return exe, nil
	}
	return p, err
}

// probeRoots are the certificates that a probe trusts: nil for the system's.
var probeRoots *x509.CertPool

// client calls at.Dial instead of the host of at.URL, whose name the
// certificate must have all the same.
func (at endpoint) client() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: probeRoots}
	tr.DisableKeepAlives = true // each question goes to who listens now
	if at.Dial != "" {
		tr.Proxy = nil
		var d net.Dialer
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, at.Dial)
		}
	}
	return &http.Client{Transport: tr}
}

func (systemdHost) Get(ctx context.Context, at endpoint, path string) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, at.URL+path, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := at.client().Do(req)
	if err != nil {
		return 0, nil, withoutURL(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, b, err
}

func (systemdHost) Proof(ctx context.Context, at endpoint, key string) error {
	c, err := client.New(client.Config{BaseURL: at.URL, HTTPClient: at.client(), APIKey: key, UserAgent: "sp/" + version})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	sb, err := c.CreateSandbox(ctx, proto.CreateSandboxRequest{TimeoutSec: 300, Metadata: map[string]string{"safepit": "upgrade-proof"}})
	if err != nil {
		return err
	}
	defer c.DeleteSandbox(context.WithoutCancel(ctx), sb.ID)
	res, err := c.Exec(ctx, sb.ID, proto.ExecRequest{Cmd: []string{"sh", "-c", "echo safepit $((40 + 2))"}})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "safepit 42" {
		return fmt.Errorf("its command answered %q, exit code %d", strings.TrimSpace(res.Stdout), res.ExitCode)
	}
	return c.DeleteSandbox(ctx, sb.ID)
}

// freeBytesAt is the free space of the disk of path.
func freeBytesAt(path string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// runningPrograms are the real paths of what the processes of this machine
// run (Linux; nothing elsewhere).
func runningPrograms() []string {
	links, _ := filepath.Glob("/proc/[0-9]*/exe")
	var out []string
	for _, l := range links {
		if p, err := os.Readlink(l); err == nil {
			out = append(out, strings.TrimSuffix(p, " (deleted)"))
		}
	}
	return out
}

// backupSQLite copies a database that is in use, as SQLite does it.
func backupSQLite(ctx context.Context, db, to string) error {
	conn, err := sql.Open("sqlite", "file:"+db+"?mode=ro")
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "VACUUM INTO ?", to); err != nil {
		os.Remove(to)
		return err
	}
	return os.Chmod(to, 0o600)
}

type hashWriter = hash.Hash

func newSHA256() hashWriter { return sha256.New() }
func newSHA512() hashWriter { return sha512.New() }

func multiWriter(w ...io.Writer) io.Writer { return io.MultiWriter(w...) }

// unpackRuntime takes from the archive of a release what the runtime needs:
// firecracker and jailer from that of Firecracker, runsc and gvisor-bin from
// that of gVisor. Nothing outside out is written.
func unpackRuntime(archive, out string, p *runtimePlan) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader
	if p.name == "firecracker" {
		z, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		r = z
	} else {
		r = bzip2.NewReader(f)
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(filepath.Clean("/"+h.Name), "/")
		var to string
		switch {
		case p.name == "firecracker":
			base := filepath.Base(name)
			for _, b := range []string{"firecracker", "jailer"} {
				if base == b+"-"+p.version+"-"+p.u.machine {
					to = b
				}
			}
		case name == "runsc" || name == "gvisor-bin" || strings.HasPrefix(name, "gvisor-bin/"):
			to = name
		}
		if to == "" {
			continue
		}
		dst := filepath.Join(out, to)
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			w, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
			if err != nil {
				return err
			}
			_, err = io.Copy(w, io.LimitReader(tr, maxRuntimeArchive))
			if err := errors.Join(err, w.Close()); err != nil {
				return err
			}
		}
	}
}
