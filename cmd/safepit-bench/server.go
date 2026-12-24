package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// server is one or two "serve" processes that make a whole safepit.
type server struct {
	ready
	procs   []*serverProc
	dataDir string
}

type serverProc struct {
	ready
	cmd   *exec.Cmd
	stdin io.Closer
}

func startProc(c serveConfig) (*serverProc, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	join := c.JoinToken
	c.JoinToken = ""
	cmd := exec.Command(exe, c.args()...)
	cmd.Env = append(os.Environ(), "SAFEPIT_JOIN_TOKEN="+join, "GODEBUG=x509usefallbackroots=1")
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &serverProc{cmd: cmd, stdin: stdin}
	// A server that never gets ready is killed, which ends the read.
	giveUp := time.AfterFunc(time.Minute, func() { cmd.Process.Kill() })
	defer giveUp.Stop()
	line, err := bufio.NewReader(stdout).ReadBytes('\n')
	if err == nil {
		err = json.Unmarshal(line, &p.ready)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("the server did not start: %w", err), p.stop())
	}
	return p, nil
}

// stop closes the server's stdin, which it takes as the end. A signal on top
// could reach it after it stopped listening for signals.
func (p *serverProc) stop() error {
	p.stdin.Close()
	kill := time.AfterFunc(time.Minute, func() { p.cmd.Process.Kill() })
	defer kill.Stop()
	return p.cmd.Wait()
}

func (s *server) stop() error {
	var errs []error
	for i := len(s.procs) - 1; i >= 0; i-- {
		errs = append(errs, s.procs[i].stop())
	}
	return errors.Join(errs...)
}

// usage adds up the counters of the processes.
func (s *server) usage(gc bool) (counters, error) {
	var sum counters
	for i, p := range s.procs {
		var c counters
		u := p.Debug + "/stats"
		if gc {
			u += "?gc=1"
		}
		b, err := getBody(u)
		if err == nil {
			err = json.Unmarshal(b, &c)
		}
		if err != nil {
			return sum, err
		}
		if i == 0 {
			sum = c
			continue
		}
		sum.add(c)
	}
	return sum, nil
}

func getBody(u string) ([]byte, error) {
	resp, err := http.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("%s: %s", resp.Status, b)
	}
	return b, err
}

// profiler saves the profiles of one phase, one set per server process.
type profiler struct {
	dir string
	srv *server
}

func (p profiler) save(name, kind, path string) {
	for i, proc := range p.srv.procs {
		b, err := getBody(proc.Debug + path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "profile %s %s: %v\n", name, kind, err)
			continue
		}
		if len(b) > 0 {
			os.WriteFile(filepath.Join(p.dir, fmt.Sprintf("%s.%d.%s.pb.gz", name, i, kind)), b, 0o644)
		}
	}
}

// start begins the CPU profile and keeps the cumulative ones as they are
// before the phase: "go tool pprof -base X.before.pb.gz X.pb.gz".
func (p profiler) start(name string) (stop func()) {
	kinds := []string{"allocs", "block", "mutex"}
	for _, k := range kinds {
		p.save(name, k+".before", "/debug/pprof/"+k)
	}
	p.save(name, "", "/cpu/start")
	return func() {
		p.save(name, "cpu", "/cpu/stop")
		for _, k := range kinds {
			p.save(name, k, "/debug/pprof/"+k)
		}
	}
}
