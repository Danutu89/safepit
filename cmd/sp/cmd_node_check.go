package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/entrycheck"
	"github.com/Danutu89/safepit/internal/handover"
)

// The entry test of a node: whether this machine may run sandboxes of others. It
// writes what it found in the data directory of the node, which looks there each
// time it is asked for a sandbox (app.nodeEntry). The sandboxes of the test run
// under a server of its own, beside the node, and nobody else sees them.

// nodeEnvFile is the configuration of safepit-node.service. Tests replace it.
var nodeEnvFile = "/etc/safepit/node.env"

// entryLimits are what a machine has to reach. With the short test, one that
// doesn't is told, and passes.
type entryLimits struct {
	distance time.Duration // to the gateway, and to the snapshot store
	disk     int           // MB/s
	port     int           // Mbit/s
	cpuGroup string        // "" = any
}

func cmdNodeCheck(args []string) error {
	envFile := envFileArg(args)
	if _, err := os.Stat(envFile); envFile != "" && err != nil {
		return fmt.Errorf("node check: --env-file: %w", err)
	}
	env, err := readEnvFile(cmp.Or(envFile, nodeEnvFile))
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("node check: %w (run it as root)", err)
	}
	if err != nil {
		return fmt.Errorf("node check: %w", err)
	}
	delete(env, "SAFEPIT_JOIN_TOKEN") // the test joins nothing
	for name, v := range env {
		if _, set := os.LookupEnv(name); !set {
			os.Setenv(name, v) // the keys of the snapshot store, and what flags read
		}
	}

	fs := flag.NewFlagSet("node check", flag.ExitOnError)
	c := addJoinFlags(fs)
	fs.String("env-file", nodeEnvFile, "`FILE` with the configuration of the node, as its systemd unit reads it")
	var limits entryLimits
	fs.DurationVar(&limits.distance, "max-distance", 15*time.Millisecond, "how far away the gateway and the snapshot store may be, as the time to connect")
	fs.IntVar(&limits.disk, "min-disk", 200, "`MB/s` that the disk of the data directory has to write and read")
	fs.IntVar(&limits.port, "min-port", 500, "`Mbit/s` between this machine and the snapshot store, each way")
	fs.StringVar(&limits.cpuGroup, "cpu-group", "", "the CPU `GROUP` that the machine has to be of, as cpu_template of the other nodes: sandboxes move and wake only within one (default: any)")
	sandboxes := fs.Int("sandboxes", 0, "how many sandboxes to try (0 = 50, or 3 with --entry-check=short)")
	atOnce := fs.Int("at-once", 10, "how many of them do something at the same time")
	anyway := fs.Bool("anyway", false, "test although sandboxes are on the node, which the test slows down")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: sp node check [flags] [<gateway-url>]\n\n"+
			"Tests whether this machine may run sandboxes, and opens its node if so: KVM and\n"+
			"CPU, disk, network, the way to the gateway and to the snapshot store, and\n"+
			"sandboxes that are made, used, put to sleep, woken and deleted. Takes minutes.\n"+
			"Run it as root on the node. It reads the configuration of the node from\n"+
			nodeEnvFile+", and flags here win over it. A node that was started with\n"+
			"--entry-check takes sandboxes only while the last test here passed.")
		fs.PrintDefaults()
	}
	all := append(unitArgs(env), args...)
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		all = append(append(args[:1:1], unitArgs(env)...), args[1:]...) // the URL stays the first
	}
	url, err := parseOneArg(fs, all)
	if err != nil {
		return err
	}
	if url = cmp.Or(url, os.Getenv("SAFEPIT_GATEWAY_URL")); url != "" {
		if err := checkGatewayURL(url); err != nil {
			return err
		}
	}
	level := *c.entryCheck
	if err := entrycheck.ValidLevel(level); err != nil {
		return err
	}
	if level == "" || level == entrycheck.Off {
		level = entrycheck.Full
	}
	if *sandboxes < 0 || *atOnce < 1 || limits.distance <= 0 || limits.disk < 0 || limits.port < 0 {
		return errors.New("node check: --sandboxes, --min-disk and --min-port must not be negative, and --at-once and --max-distance must be above 0")
	}
	if *sandboxes == 0 {
		*sandboxes = 50
		if level == entrycheck.Short {
			*sandboxes = 3
		}
	}
	if st, err := os.Stat(*c.dataDir); err != nil || !st.IsDir() {
		return fmt.Errorf("node check: %s is not the data directory of a node: install it first, or name it with --data-dir", *c.dataDir)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	running, busy := nodeOn(ctx, *c.dataDir)
	if busy > 0 && !*anyway {
		return fmt.Errorf("node check: %d sandboxes are on this node, and the test takes its memory and CPUs: move them away first (sp node drain), or add --anyway", busy)
	}

	out := io.Writer(cliOut)
	if *asJSON {
		out = cliErr
	}
	t := &entryTest{flags: c, url: url, level: level, limits: limits, sandboxes: *sandboxes, atOnce: *atOnce, out: out}
	fmt.Fprintf(out, "entry test (%s) of this machine\n", level)
	res := t.run(ctx)
	if ctx.Err() != nil {
		return errors.New("node check: interrupted; nothing was recorded")
	}
	if err := entrycheck.Save(*c.dataDir, res); err != nil {
		return fmt.Errorf("node check: record the result: %w", err)
	}
	if *asJSON {
		enc := json.NewEncoder(cliOut)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
			return err
		}
	}
	if !res.Passed {
		var failed []string
		for _, ch := range res.Checks {
			if ch.Status == entrycheck.Fail {
				failed = append(failed, ch.Name)
			}
		}
		return fmt.Errorf("this machine did not pass (%s): its node stays closed for new sandboxes. Fix that, and run sp node check again", strings.Join(failed, ", "))
	}
	if running {
		fmt.Fprintln(out, "passed: the node takes sandboxes from its next heartbeat on, within seconds")
	} else {
		fmt.Fprintln(out, "passed: the node takes sandboxes once it runs")
	}
	return nil
}

// envFileArg is the value of --env-file in args, which counts before the other
// flags are read: some have their default from it.
func envFileArg(args []string) string {
	for i, a := range args {
		name, v, has := strings.Cut(strings.TrimPrefix(a, "-"), "=")
		if name = strings.TrimPrefix(name, "-"); name != "env-file" || !strings.HasPrefix(a, "-") {
			continue
		}
		if has {
			return v
		}
		if i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// unitArgs are the flags that safepit-node.service gives sp join from env.
func unitArgs(env map[string]string) []string {
	var args []string
	for _, f := range [][2]string{{"data-dir", "SAFEPIT_DATA_DIR"}, {"runtime", "SAFEPIT_RUNTIME"}, {"id", "SAFEPIT_NODE_ID"}, {"snapshots", "SAFEPIT_SNAPSHOTS"}} {
		if v := env[f[1]]; v != "" {
			args = append(args, "--"+f[0]+"="+v)
		}
	}
	return append(args, strings.Fields(env["SAFEPIT_EXTRA_ARGS"])...)
}

// nodeOn reports whether a node runs on dataDir, and how many sandboxes it has.
func nodeOn(ctx context.Context, dataDir string) (running bool, sandboxes int) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	names, _ := handover.Instances(dataDir)
	for _, name := range names {
		raw, err := app.ReadStatus(ctx, dataDir, name)
		var st app.Status
		if err != nil || json.Unmarshal(raw, &st) != nil {
			continue
		}
		running = true
		sandboxes += total(st.Sandboxes)
	}
	return running, sandboxes
}
