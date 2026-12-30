package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	rpprof "runtime/pprof"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// serveConfig is what "run" asks of the server process. The server is the one
// of cmd/sp (internal/app); around it there is only a second listener with
// the process's counters and profiles, which the product does not have.
type serveConfig struct {
	Role         string
	Runtime      string
	DataDir      string
	Store        string
	Snapshots    string
	GatewayURL   string
	JoinToken    string
	AdvertiseURL string
	Listen       string
	NoJailer     bool
	ReadyVMs     int
	ReadyMemory  int // MiB
	Hibernate    time.Duration
	Tick         time.Duration
	// EgressHost lets sandboxes reach the machine of the benchmark, where the
	// egress targets listen. Safepit never does that on an isolating runtime, so
	// such a node is not built by internal/app.
	EgressHost bool
	// RootCA is a PEM file with the CA of the egress target.
	RootCA string
	// BlockProfile turns on block and mutex profiles, which cost time.
	BlockProfile bool
}

// ready is the line the server prints once it answers.
type ready struct {
	URL       string `json:"url"`
	Key       string `json:"key"`
	JoinToken string `json:"join_token"`
	Debug     string `json:"debug"`
}

func (c *serveConfig) flags(fs *flag.FlagSet) {
	fs.StringVar(&c.Role, "role", "all", "")
	fs.StringVar(&c.Runtime, "runtime", "local", "")
	fs.StringVar(&c.DataDir, "data-dir", "", "")
	fs.StringVar(&c.Store, "store", "", "")
	fs.StringVar(&c.Snapshots, "snapshots", "", "")
	fs.StringVar(&c.GatewayURL, "gateway", "", "")
	fs.StringVar(&c.JoinToken, "join-token", os.Getenv("SAFEPIT_JOIN_TOKEN"), "")
	fs.StringVar(&c.AdvertiseURL, "advertise-url", "", "")
	fs.StringVar(&c.Listen, "listen", "127.0.0.1:0", "")
	fs.BoolVar(&c.NoJailer, "no-jailer", false, "")
	fs.IntVar(&c.ReadyVMs, "ready-vms", 0, "")
	fs.IntVar(&c.ReadyMemory, "ready-vms-memory", 0, "")
	fs.DurationVar(&c.Hibernate, "hibernate-after", 0, "")
	fs.DurationVar(&c.Tick, "tick", 0, "")
	fs.BoolVar(&c.EgressHost, "egress-host", false, "")
	fs.StringVar(&c.RootCA, "root-ca", "", "")
	fs.BoolVar(&c.BlockProfile, "block-profile", false, "")
}

func (c serveConfig) args() []string {
	a := []string{"serve", "-role", c.Role, "-runtime", c.Runtime, "-data-dir", c.DataDir, "-store", c.Store,
		"-snapshots", c.Snapshots, "-gateway", c.GatewayURL, "-advertise-url", c.AdvertiseURL, "-listen", c.Listen,
		"-hibernate-after", c.Hibernate.String(), "-tick", c.Tick.String(), "-root-ca", c.RootCA,
		"-ready-vms", strconv.Itoa(c.ReadyVMs), "-ready-vms-memory", strconv.Itoa(c.ReadyMemory)}
	for name, on := range map[string]bool{"-no-jailer": c.NoJailer, "-egress-host": c.EgressHost, "-block-profile": c.BlockProfile} {
		if on {
			a = append(a, name)
		}
	}
	return a
}

func cmdServe(args []string) error {
	var c serveConfig
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	c.flags(fs)
	fs.Parse(args)
	if c.RootCA != "" {
		pem, err := os.ReadFile(c.RootCA)
		if err != nil {
			return err
		}
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(pem)
		// Together with GODEBUG=x509usefallbackroots=1, set by "run".
		x509.SetFallbackRoots(pool)
	}
	if c.BlockProfile {
		goruntime.SetBlockProfileRate(10_000)
		goruntime.SetMutexProfileFraction(10)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	cfg := app.Config{
		Role: c.Role, Runtime: c.Runtime, DataDir: c.DataDir, Store: c.Store, Snapshots: c.Snapshots,
		GatewayURL: c.GatewayURL, JoinToken: c.JoinToken, AdvertiseURL: c.AdvertiseURL, Listen: c.Listen,
		NoJailer: c.NoJailer, HibernateAfter: c.Hibernate, TickInterval: c.Tick, TLS: "off",
		NodeID: "bench", Logger: log, ReadyVMs: c.ReadyVMs, ReadyVMsMemory: c.ReadyMemory,
	}
	if c.EgressHost {
		cfg.Role = "gateway"
	}
	a, err := app.Start(ctx, cfg)
	if err != nil {
		return err
	}
	defer a.Close()
	if c.EgressHost {
		closeNode, err := egressNode(ctx, c, a, log)
		if err != nil {
			return err
		}
		defer closeNode()
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		s, err := readUsage(c.DataDir, r.URL.Query().Get("gc") != "")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(s)
	})
	mux.HandleFunc("GET /ready-vms", func(w http.ResponseWriter, _ *http.Request) {
		var st runtime.ReadyStats
		if a.Node != nil {
			st, _ = a.Node.ReadyVMs()
		}
		json.NewEncoder(w).Encode(st)
	})
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	// /debug/pprof/profile lasts a time chosen beforehand; these two bracket a
	// phase of unknown length.
	var cpuMu sync.Mutex
	cpu := new(bytes.Buffer) // of the profile that runs, or of the last one
	mux.HandleFunc("GET /cpu/start", func(w http.ResponseWriter, _ *http.Request) {
		cpuMu.Lock()
		defer cpuMu.Unlock()
		next := new(bytes.Buffer)
		if err := rpprof.StartCPUProfile(next); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		cpu = next
	})
	mux.HandleFunc("GET /cpu/stop", func(w http.ResponseWriter, _ *http.Request) {
		cpuMu.Lock()
		defer cpuMu.Unlock()
		rpprof.StopCPUProfile()
		w.Write(cpu.Bytes())
	})
	go http.Serve(ln, mux)

	if err := json.NewEncoder(os.Stdout).Encode(ready{
		URL: a.URL, Key: a.APIKey, JoinToken: a.JoinToken, Debug: "http://" + ln.Addr().String(),
	}); err != nil {
		return err
	}
	// The parent holds our stdin: if it dies, we go too.
	go func() {
		io.Copy(io.Discard, os.Stdin)
		stop()
	}()
	<-ctx.Done()
	return nil
}

// egressNode joins a node that differs from the one of internal/app only in
// EgressHostAccess.
func egressNode(ctx context.Context, c serveConfig, a *app.App, log *slog.Logger) (func(), error) {
	rt, err := runtime.Open(c.Runtime, c.DataDir, runtime.Options{NoJailer: c.NoJailer})
	if err != nil {
		return nil, err
	}
	snaps, err := snapshot.Open(c.Snapshots, c.DataDir)
	if err != nil {
		return nil, errors.Join(err, rt.Close())
	}
	n := node.New(node.Config{
		ID: "bench", Runtime: rt, Snapshots: snaps, EgressHostAccess: true, Logger: log,
		StateDir: c.DataDir, SnapshotsPrivate: true, TokenPath: filepath.Join(c.DataDir, "node-token"),
	})
	go n.Run(ctx)
	return func() { n.Close() }, n.Join(ctx, node.JoinConfig{GatewayURL: a.URL, JoinToken: a.JoinToken})
}
