// Command Safepit is the single binary of the platform:
//
//	sp server                 gateway + node on this machine (single VPS, dev)
//	sp server --role=gateway  control plane only (k3s Deployment)
//	sp server --role=node     node only (k3s DaemonSet, direct mode)
//	sp join <url>             add this machine as a node (outbound tunnel, no open port)
//	sp run -- <cmd...>        one-shot: start everything locally, run cmd in a fresh sandbox
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/telemetry"
	buildversion "github.com/Danutu89/safepit/internal/version"
)

// A var of its own, so that tests can be another version.
var version = buildversion.Version

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(2)
	}
	os.Args = helpArgs(os.Args)
	var err error
	var code int // of the command that ran; with err, 1 if it is 0
	switch os.Args[1] {
	case "server":
		if isServerUpgrade(os.Args[2:]) {
			code, err = cmdServerUpgrade(os.Args[3:])
		} else {
			err = cmdServer(os.Args[2:])
		}
	case "join":
		err = cmdJoin(os.Args[2:])
	case "token":
		err = cmdToken(os.Args[2:])
	case "admin":
		err = cmdAdmin(os.Args[2:])
	case "owner":
		err = cmdOwner(os.Args[2:])
	case "key":
		err = cmdKey(os.Args[2:])
	case "secret":
		err = cmdSecret(os.Args[2:])
	case "node":
		err = cmdNode(os.Args[2:])
	case "migrate":
		code, err = cmdMigrate(os.Args[2:])
	case "snapshot":
		err = cmdSnapshot(os.Args[2:])
	case "snapshots":
		err = cmdSnapshots(os.Args[2:])
	case "doctor":
		err = cmdDoctor(os.Args[2:])
	case "login":
		err = cmdLogin(os.Args[2:])
	case "connect":
		err = cmdConnect(os.Args[2:])
	case "code":
		err = cmdCode(os.Args[2:])
	case "agent":
		err = cmdAgent(os.Args[2:])
	case "create":
		err = cmdCreate(os.Args[2:])
	case "ls":
		err = cmdLs(os.Args[2:])
	case "status":
		err = cmdStatus(os.Args[2:])
	case "logs":
		code, err = cmdJobs(append([]string{"logs"}, os.Args[2:]...))
	case "preview":
		err = cmdPreview(os.Args[2:])
	case "templates":
		err = cmdTemplates(os.Args[2:])
	case "template":
		err = cmdTemplate(os.Args[2:])
	case "whoami":
		err = cmdWhoami(os.Args[2:])
	case "mcp":
		err = cmdMCP(os.Args[2:])
	case "exec":
		code, err = cmdExec(os.Args[2:])
	case "shell":
		code, err = cmdShell(os.Args[2:])
	case "desktop":
		err = cmdDesktop(os.Args[2:])
	case "tunnel":
		err = cmdTunnel(os.Args[2:])
	case "ssh-config":
		err = cmdSSHConfig(os.Args[2:])
	case "cp":
		err = cmdCp(os.Args[2:])
	case "firewall":
		err = cmdFirewall(os.Args[2:])
	case "access":
		err = cmdAccess(os.Args[2:])
	case "pause":
		err = cmdPause(os.Args[2:])
	case "resume":
		err = cmdResume(os.Args[2:])
	case "history":
		err = cmdHistory(os.Args[2:])
	case "output":
		err = cmdOutput(os.Args[2:])
	case "webhook":
		err = cmdWebhook(os.Args[2:])
	case "fork":
		err = cmdFork(os.Args[2:])
	case "restore":
		err = cmdRestore(os.Args[2:])
	case "rebuild":
		err = cmdRebuild(os.Args[2:])
	case "set":
		err = cmdSet(os.Args[2:])
	case "resize":
		err = cmdResize(os.Args[2:])
	case "jobs":
		code, err = cmdJobs(os.Args[2:])
	case "skills":
		err = cmdSkills(os.Args[2:])
	case "rm":
		err = cmdRm(os.Args[2:])
	case "run":
		code, err = cmdRun(os.Args[2:])
	case "upgrade", "update":
		err = cmdUpgrade(os.Args[2:])
	case "release":
		err = cmdRelease(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Println("safepit", version)
	case "help", "-h", "-help", "--help":
		usage(os.Stdout)
	default:
		fmt.Fprint(os.Stderr, unknownCommand(os.Args[1]))
		os.Exit(2)
	}
	if err != nil {
		printError(os.Stderr, err)
		code = max(code, 1)
	}
	if code != 0 {
		os.Exit(code)
	}
}

// printError escapes what a server or a node put in the error. Joined errors
// stay one per line.
func printError(w io.Writer, err error) {
	lines := strings.Split(err.Error(), "\n")
	for i, l := range lines {
		lines[i] = sanitizeCell(l)
	}
	fmt.Fprintln(w, "sp:", strings.Join(lines, "\n"))
}

func defaultDataDir() string {
	if d := os.Getenv("SAFEPIT_DATA_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".safepit"
	}
	return filepath.Join(home, ".safepit")
}

type commonFlags struct {
	runtime     *string
	noJailer    *bool
	noSnapshots *bool
	noReporting *bool
	directIO    *bool
	portableCPU *bool
	oneCPU      *bool
	bootTimeout *time.Duration
	restores    *int
	readyVMs    *int
	readyMemory *int
	liveVCPUs   *int
	liveMemory  *int
	shareTrust  *string
	shareSign   *string
	dataDir     *string
	idle        *time.Duration
	hibernate   *time.Duration
	verbose     *bool
	egressAllow *string
	egressPriv  *bool
	capacity    *int
	nodeID      *string
	instance    *string
	handedFor   *time.Duration
	joinToken   *string
	advertise   *string
	listen      *string
	publicURL   *string
	domain      *string
	storeKind   *string
	role        *string
	gatewayURL  *string
	snapshots   *string
	metrics     *string
	otel        otelFlags
	sharedCPU   node.CPUSettings
	resources   node.ResourceSettings
	labels      proto.NodeLabels
}

func addNodeFlags(fs *flag.FlagSet, c *commonFlags) {
	c.runtime = fs.String("runtime", "auto", "auto | firecracker | gvisor | local")
	noJailer, _ := strconv.ParseBool(os.Getenv("SAFEPIT_NO_JAILER"))
	c.noJailer = fs.Bool("no-jailer", noJailer, "run Firecracker without its jailer: no chroot, no user per VM, no cgroup limits (default: refuse to start when the jailer can't be used)")
	hideEnv(fs, "no-jailer", "SAFEPIT_NO_JAILER")
	c.noSnapshots = fs.Bool("no-template-snapshots", false, "boot every microVM instead of restoring a snapshot of its template (Firecracker)")
	c.noReporting = fs.Bool("no-free-page-reporting", false, "keep the memory that a sandbox frees with its microVM until that ends, instead of giving it back to this machine (Firecracker)")
	c.directIO = fs.Bool("firecracker-direct-io", false, "keep the disks of microVMs out of this machine's page cache, which has them a second time: for fast disks and much memory in use; it needs the build of Firecracker that selfhost.sh installs, and holds for microVMs made from then on (Firecracker)")
	c.portableCPU = fs.Bool("portable-cpu", false, "on Intel Sapphire, Emerald and Granite Rapids and AMD Zen 4 and 5, show microVMs only the CPU features of an older generation, so that their snapshots also run on the other steppings and models with the same profile (Firecracker; no AVX-512 or AMX). Snapshots and hibernated sandboxes from before need the node without it")
	c.oneCPU = fs.Bool("one-cpu-per-vm", false, "keep each microVM on one CPU of this machine, however many vCPUs it has: on EC2 with nested virtualization fewer are lost, and all are much slower (Firecracker)")
	c.bootTimeout = fs.Duration("boot-timeout", runtime.DefaultBootTimeout, "how long a starting microVM may take to answer; raise it on a machine that starts many at once")
	c.restores = fs.Int("restore-concurrency", 0, "snapshots Firecracker loads at once (0 = 1 where the machine is or may be a VM, else a few)")
	c.readyVMs = fs.Int("ready-vms", 0, "microVMs to keep restored ahead of time, so that a create takes one instead of waiting for a restore; they use memory (Firecracker; 0 = none)")
	c.readyMemory = fs.Int("ready-vms-memory", 0, fmt.Sprintf("MiB of memory all VMs of --ready-vms may take together (0 = the default, %d)", runtime.DefaultReadyMemoryMiB))
	c.liveVCPUs = fs.Int("live-resize-vcpus-max", 0, "let sandboxes grow to this many vCPUs without a restart: their microVMs boot with that many, and use those of their size (Firecracker with its jailer; 0 = more vCPUs need a restart)")
	c.liveMemory = fs.Int("live-resize-memory-max", 0, "let sandboxes grow to this many `MiB` of memory without a restart, at most five times what they started with (Firecracker with its jailer; 0 = more memory needs a restart)")
	c.shareTrust = fs.String("template-snapshots-trust", "", "PEM file of public keys: take template snapshots that one of them signed from the S3 store of --snapshots (Firecracker)")
	c.shareSign = fs.String("template-snapshots-sign", "", "PEM file of an Ed25519 private key: publish the template snapshots of this node to that store, signed with it; whoever has the key can run code in every sandbox of the nodes that trust it (Firecracker)")
	c.egressPriv = fs.Bool("egress-allow-private", false, "let the sandboxes on this machine reach private addresses (10.0.0.0/8, 192.168.0.0/16...) when their egress policy doesn't say block_private")
	c.dataDir = fs.String("data-dir", defaultDataDir(), "state, snapshots and sandboxes")
	c.idle = fs.Duration("idle-timeout", 5*time.Minute, "auto-pause after this long idle (0 = never)")
	c.hibernate = fs.Duration("hibernate-after", 30*time.Minute, "snapshot paused sandboxes to disk after (0 = never)")
	c.sharedCPU = node.DefaultCPUSettings
	fs.Var(&c.sharedCPU, "shared-cpu", "when sandboxes of owners with the limit \"cpu\": \"shared\" get fewer vCPUs, as `NAME=VALUE,...`: see CONFIGURATION.md; what is left out stays")
	c.capacity = fs.Int("capacity", 0, "max sandboxes on this node, beside what its memory and CPUs allow (0 = unlimited)")
	c.resources = node.DefaultResources
	fs.IntVar(&c.resources.KeepMemoryMiB, "keep-memory", 0, "`MiB` of memory that this node keeps for itself (0 = a sixteenth, from 256 to 4096)")
	fs.IntVar(&c.resources.KeepCPUs, "keep-cpus", 0, "CPUs that this node keeps for itself")
	fs.IntVar(&c.resources.KeepDiskMiB, "keep-disk", 0, "with less than this many `MiB` of disk free, this node takes no new sandboxes (0 = a twentieth, up to 20480)")
	fs.Float64Var(&c.resources.MemoryOvercommit, "memory-overcommit", c.resources.MemoryOvercommit, "how many times this node gives out its memory (0 = don't count it)")
	fs.Float64Var(&c.resources.CPUOvercommit, "cpu-overcommit", c.resources.CPUOvercommit, "how many times this node gives out its CPUs (0 = don't count them)")
	fs.IntVar(&c.resources.PortMbps, "port-speed", 0, "speed of this machine's network port in `Mbit/s`: sandboxes with an egress_rate are spread by it (0 = not known)")
	fs.Var(&c.labels, "label", "`NAME=VALUE` of this machine, for the pools of nodes: provider, zone, kind (metal or vm) or pool; repeat it for more. It counts when the node joins for the first time, then sp node label changes it")
	c.nodeID = fs.String("id", "", "node id (default: hostname)")
	c.snapshots = fs.String("snapshots", "", "snapshot store: disk:<dir> (default <data-dir>/snapshots) or s3://bucket/prefix?endpoint=…&region=…")
	c.verbose = fs.Bool("v", false, "debug logs")
	c.metrics = fs.String("metrics-listen", "", "private IP:port for metrics in the format of Prometheus, without a key; never the public address, e.g. 127.0.0.1:9464 (default: no metrics)")
	addOtelFlags(fs, &c.otel)
	c.instance = fs.String("instance", "", "name of this server among those on the same --data-dir, for sp server handover and status (default: the role)")
	c.handedFor = fs.Duration("handover-timeout", app.DefaultDrainTimeout, "after sp server handover: how long the old process keeps the connections that are still open")
}

// hideEnv is for a flag whose default comes from the environment variable env:
// the help names the variable instead of printing its value, which may be a
// secret. The value itself stays the flag's default.
func hideEnv(fs *flag.FlagSet, name, env string) {
	f := fs.Lookup(name)
	f.DefValue = ""
	f.Usage += " (env $" + env + ")"
}

// logger writes to stderr and, once telemetry is on, sends the same records
// over OTLP (telemetry.Handler).
func logger(verbose bool) *slog.Logger {
	lvl := slog.LevelInfo
	if verbose {
		lvl = slog.LevelDebug
	}
	return slog.New(telemetry.NewHandler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl})))
}

func egressPolicy(allow string, allowPrivate bool) *proto.EgressPolicy {
	if allow == "" {
		return nil
	}
	var domains []string
	for _, d := range strings.Split(allow, ",") {
		if d = strings.TrimSpace(d); d != "" {
			domains = append(domains, d)
		}
	}
	p := &proto.EgressPolicy{AllowDomains: domains}
	if allowPrivate {
		p.BlockPrivate = new(bool) // false
	}
	return p
}

func cmdServer(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "handover":
			return cmdHandover("server", args[1:])
		case "status":
			return cmdServerStatus(args[1:])
		}
	}
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	var c commonFlags
	addNodeFlags(fs, &c)
	c.role = fs.String("role", "all", "all | gateway | node")
	c.listen = fs.String("listen", ":8080", "listen address (gateway; node in direct mode)")
	adminListen := fs.String("admin-listen", "", "address for the admin API, with the TLS of the gateway; keep it private, e.g. 127.0.0.1:8081 (default: no admin API)")
	backupStamp := fs.String("backup-stamp", "", "`FILE` that your backup of the database touches each time it ends well, for the metric of its age (default: none)")
	loginURL := fs.String("login-url", "", "`URL` of a service where people log in to get an API key with sp login (default: none, sp login asks for a key)")
	browserOrigins := fs.String("browser-origins", "", "`origins` of the web pages that may open terminals and files with the browser tokens of the admin API, comma-separated, such as https://app.example.com (default: none)")
	region := fs.String("region", os.Getenv("SAFEPIT_REGION"), "`name` of the region that this installation is, such as eu, for the API keys and join tokens it makes; the same on every gateway of a database, which keeps it (default: none)")
	hideEnv(fs, "region", "SAFEPIT_REGION")
	c.publicURL = fs.String("public-url", "", "public URL of the gateway (default http://localhost:<port>, or the --listen address if localhost does not reach it)")
	c.domain = fs.String("domain", "localhost", "preview domain: <port>-<id>.safepit.<domain>")
	previewDNS := fs.String("preview-dns", "", "private IP:port on which to answer DNS queries for the preview hosts with that IP, for split DNS in a VPN (UDP; needs --domain; default off)")
	c.joinToken = fs.String("join-token", os.Getenv("SAFEPIT_JOIN_TOKEN"), "token nodes join with (default: random)")
	hideEnv(fs, "join-token", "SAFEPIT_JOIN_TOKEN")
	c.storeKind = fs.String("store", "", "store DSN: sqlite:<path> (default <data-dir>/safepit.db) | file | memory | postgres://…")
	dbMaxConns := fs.Int("db-max-conns", 0, fmt.Sprintf("connections to Postgres that this gateway opens at most, from %d to %d; all gateways together must stay below max_connections of the server (0 = the default, %d)", store.MinMaxConns, store.MaxMaxConns, store.DefaultMaxConns))
	migrate := fs.String("migrate", "", "auto | off: whether to bring the schema of an older database up to date at the start; with off, sp migrate does it before (default: off with --ha on Postgres, else auto)")
	previewSecret := fs.String("preview-secret", os.Getenv("SAFEPIT_PREVIEW_SECRET"), "HMAC secret for preview tokens (default: generated and persisted in <data-dir>/preview-secret)")
	hideEnv(fs, "preview-secret", "SAFEPIT_PREVIEW_SECRET")
	reaperInterval := fs.Duration("reaper-interval", 30*time.Second, "how often the timeout_sec reaper destroys expired sandboxes (0 = the default)")
	historyRetention := fs.Duration("history-retention", 0, "delete usage events and the records of destroyed sandboxes older than this, at least 24h (0 = keep everything)")
	eventRetention := fs.Duration("event-retention", 30*24*time.Hour, "keep the events of the admin API this long, at least 24h")
	rateLimit := fs.Float64("rate-limit", 0, "per-API-key request rate limit in req/s, from 0.001 to 1000000 (0 = off)")
	rateBurst := fs.Int("rate-burst", 0, "per-API-key token bucket burst, up to 1000000 and to a day of --rate-limit, which it needs (0 = ceil(rate-limit), at least 1)")
	maxPerOwner := fs.Int("max-sandboxes-per-owner", 0, "max live sandboxes per owner (0 = unlimited, 429 above it)")
	ha := fs.Bool("ha", false, "run as an HA gateway replica on a shared SQL store (gateway/all roles; shared leases, quota, rate limit and node relay)")
	relayListen := fs.String("relay-listen", "", "with --ha and Postgres, for replicas on several hosts: host:port to take their requests on, over TLS with the cluster secret, or host:first-last, of which each process takes the first free port, so that one can hand over to another (default: a Unix socket in --data-dir, for replicas on one host)")
	relayAdvertise := fs.String("relay-advertise", "", "host:port at which the other replicas reach --relay-listen, or as many ports as that has (default: the same)")
	reusePort := fs.Bool("reuse-port", false, "SO_REUSEPORT on the gateway listener: several gateway processes bind the same --listen port (linux/darwin)")
	shutdownTimeout := fs.Duration("shutdown-timeout", 30*time.Second, "graceful shutdown: how long to drain in-flight requests (0 = don't wait)")
	drainDelay := fs.Duration("drain-delay", 15*time.Second, "with --ha: how long a replica that stops goes on serving after /readyz says no, until the load balancer has noticed; skipped when no other replica is there")
	drainTimeout := fs.Duration("drain-timeout", 0, "with --ha and --role=gateway: how long a replica that stops then waits for all it has, also terminals, tunnels and previews (0 = as long as --shutdown-timeout)")
	tlsMode := fs.String("tls", "auto", "TLS mode: auto | acme | files | off (auto: files if --tls-cert/--tls-key; acme if a real --domain without explicit --listen/--public-url; else off)")
	tlsCert := fs.String("tls-cert", "", "files mode: certificate PEM (hot-reloaded)")
	tlsKey := fs.String("tls-key", "", "files mode: private key PEM (hot-reloaded)")
	tlsPreviewCert := fs.String("tls-preview-cert", "", "wildcard preview certificate PEM for <port>-<id>.safepit.<domain> (hot-reloaded)")
	tlsPreviewKey := fs.String("tls-preview-key", "", "wildcard preview private key PEM")
	tlsPreviewACME := fs.Bool("tls-preview-acme", false, "acme: issue per-host preview certificates (only live sandboxes with preview_auth=token; CT logs expose the id)")
	joinTokenTTL := fs.Duration("join-token-ttl", 24*time.Hour, "expiry of the auto-generated join token (0 = no expiry)")
	nodeTokenTTL := fs.Duration("node-token-ttl", 168*time.Hour, "rotate node tokens older than this (0 = off)")
	acmeEmail := fs.String("acme-email", "", "acme: account email")
	acmeDirectory := fs.String("acme-directory", "", "acme: directory URL (e.g. Let's Encrypt staging)")
	c.egressAllow = fs.String("egress-allow", "", "default egress allowlist, comma-separated (\"*\" = everything; empty = deny)")
	c.gatewayURL = fs.String("gateway-url", os.Getenv("SAFEPIT_GATEWAY_URL"), "role=node: gateway URL")
	hideEnv(fs, "gateway-url", "SAFEPIT_GATEWAY_URL")
	c.advertise = fs.String("advertise-url", os.Getenv("SAFEPIT_ADVERTISE_URL"), "role=node: URL the gateway dials (direct mode)")
	hideEnv(fs, "advertise-url", "SAFEPIT_ADVERTISE_URL")
	parseFlags(fs, args)
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	if *shutdownTimeout < 0 {
		return fmt.Errorf("--shutdown-timeout %v: must not be negative (0 = don't wait)", *shutdownTimeout)
	}
	if err := checkDrain(fs, *ha, *drainDelay, *drainTimeout); err != nil {
		return err
	}
	otel, err := c.otel.config()
	if err != nil {
		return err
	}
	if *c.storeKind == "" {
		*c.storeKind = "sqlite:" + filepath.Join(*c.dataDir, "safepit.db")
	}
	listenSet, publicURLSet := false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "listen":
			listenSet = true
		case "public-url":
			publicURLSet = true
		}
	})
	resolvedTLS, err := app.ResolveTLSMode(*tlsMode, *tlsCert, *tlsKey, *c.domain, listenSet, publicURLSet)
	if err != nil {
		return err
	}
	if *c.role == "node" && *c.gatewayURL != "" {
		if err := checkGatewayURL(*c.gatewayURL); err != nil {
			return err
		}
	}
	public := *c.publicURL
	if public == "" && *c.role != "node" && resolvedTLS != app.TLSModeACME {
		scheme := "http"
		if resolvedTLS == app.TLSModeFiles {
			scheme = "https"
		}
		if localhostReaches(*c.listen, net.DefaultResolver.LookupHost) {
			public = defaultPublicURL(scheme, *c.listen)
		}
	}
	limit := stopLimit{commands: *shutdownTimeout}
	if *ha {
		limit.delay = *drainDelay
		if *c.role == "gateway" && *drainTimeout > 0 {
			limit.commands = *drainTimeout
		}
	}
	return serve(app.Config{
		Role:                 *c.role,
		Listen:               *c.listen,
		AdminListen:          *adminListen,
		MetricsListen:        *c.metrics,
		BackupStamp:          *backupStamp,
		LoginURL:             *loginURL,
		Region:               *region,
		BrowserOrigins:       *browserOrigins,
		PublicURL:            public,
		DataDir:              *c.dataDir,
		Store:                *c.storeKind,
		DBMaxConns:           *dbMaxConns,
		Migrate:              *migrate,
		Domain:               *c.domain,
		PreviewDNS:           *previewDNS,
		Runtime:              *c.runtime,
		NoJailer:             *c.noJailer,
		NoTemplateSnapshots:  *c.noSnapshots,
		NoFreePageReporting:  *c.noReporting,
		FirecrackerDirectIO:  *c.directIO,
		PortableCPU:          *c.portableCPU,
		OneCPUPerVM:          *c.oneCPU,
		BootTimeout:          *c.bootTimeout,
		RestoreConcurrency:   *c.restores,
		ReadyVMs:             *c.readyVMs,
		ReadyVMsMemory:       *c.readyMemory,
		LiveResizeVCPUs:      *c.liveVCPUs,
		LiveResizeMemory:     *c.liveMemory,
		JoinToken:            *c.joinToken,
		JoinTokenTTL:         *joinTokenTTL,
		NodeTokenTTL:         *nodeTokenTTL,
		GatewayURL:           *c.gatewayURL,
		AdvertiseURL:         *c.advertise,
		NodeID:               *c.nodeID,
		Capacity:             *c.capacity,
		IdleTimeout:          *c.idle,
		HibernateAfter:       *c.hibernate,
		SharedCPU:            c.sharedCPU,
		Resources:            c.resources,
		NodeLabels:           c.labels,
		Snapshots:            *c.snapshots,
		PreviewSecret:        *previewSecret,
		ReaperInterval:       *reaperInterval,
		HistoryRetention:     *historyRetention,
		EventRetention:       *eventRetention,
		RateLimit:            *rateLimit,
		RateBurst:            *rateBurst,
		MaxSandboxesPerOwner: *maxPerOwner,
		DefaultEgress:        egressPolicy(*c.egressAllow, false),
		EgressAllowPrivate:   *c.egressPriv,
		HA:                   *ha,
		DrainDelay:           *drainDelay,
		RelayListen:          *relayListen,
		RelayAdvertise:       *relayAdvertise,
		ReusePort:            *reusePort,
		TLS:                  resolvedTLS,
		TLSCert:              *tlsCert,
		TLSKey:               *tlsKey,
		TLSPreviewCert:       *tlsPreviewCert,
		TLSPreviewKey:        *tlsPreviewKey,
		TLSPreviewACME:       *tlsPreviewACME,
		ACMEEmail:            *acmeEmail,
		ACMEDirectory:        *acmeDirectory,
		ListenExplicit:       listenSet,
		PublicURLExplicit:    publicURLSet,
		Logger:               logger(*c.verbose),
		Telemetry:            otel,

		TemplateSnapshotsTrust: *c.shareTrust,
		TemplateSnapshotsSign:  *c.shareSign,
		Instance:               *c.instance,
		HandedOverFor:          *c.handedFor,
	}, limit, func(a *app.App) {
		printServerInfo(os.Stderr, a, keyCreateCommand(*c.dataDir, *c.storeKind))
	})
}

// defaultPublicURL is http://localhost:<port> for a gateway that localhost
// reaches. For any other --listen it is "": app uses the address it bound.
func defaultPublicURL(scheme, listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return ""
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return ""
	}
	if ip := net.ParseIP(host); host != "" && host != "localhost" && host != "127.0.0.1" && host != "::1" && (ip == nil || !ip.IsUnspecified()) {
		return ""
	}
	return scheme + "://localhost:" + port
}

// localhostReaches reports whether the name localhost leads to listen. It is
// asked only about ::1: many Linux machines give localhost just 127.0.0.1,
// where a gateway on ::1 doesn't answer.
func localhostReaches(listen string, lookup func(context.Context, string) ([]string, error)) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.To4() != nil || !ip.IsLoopback() {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	addrs, err := lookup(ctx, "localhost")
	return err == nil && slices.ContainsFunc(addrs, func(a string) bool { return ip.Equal(net.ParseIP(a)) })
}

// printServerInfo tells the operator what started and how to use it. The join
// token goes in the environment of the printed command: every process of the
// machine can read arguments. keyCreate is the command that makes an API key.
func printServerInfo(w io.Writer, a *app.App, keyCreate string) {
	if a.URL != "" {
		fmt.Fprintf(w, "Safepit %s: gateway on %s\n", version, a.URL)
	}
	if a.AdminURL != "" {
		fmt.Fprintf(w, "  admin API: %s (tokens: sp admin create)\n", a.AdminURL)
	}
	if a.MetricsURL != "" {
		fmt.Fprintf(w, "  metrics:   %s\n", a.MetricsURL)
	}
	if a.Node != nil {
		fmt.Fprintf(w, "  node:      %s\n", a.Node.ID())
	}
	if a.APIKey != "" {
		fmt.Fprintf(w, "  API key:   %s\n", a.APIKey)
		fmt.Fprintf(w, "  try:      curl -s -H 'Authorization: Bearer %s' -X POST %s/v1/sandboxes\n", a.APIKey, a.URL)
	} else if a.APIKeysRevoked {
		fmt.Fprintf(w, "  API key:   none active, all were revoked; make one: %s\n", keyCreate)
	} else if a.ExistingAPIKey {
		fmt.Fprintf(w, "  API key:   already in the store (shown once, when it was made); make another: %s\n", keyCreate)
	}
	if a.JoinToken != "" {
		fmt.Fprintf(w, "  add a VPS: SAFEPIT_JOIN_TOKEN=%s sp join %s\n", a.JoinToken, a.URL)
	}
}

// checkGatewayURL refuses a URL that a node can't join, before it is printed
// or logged. A password in it is not used: the join token takes its place.
func checkGatewayURL(url string) error {
	if _, err := client.NormalizeURL(url); err != nil {
		return fmt.Errorf("gateway URL: %w", err)
	}
	return nil
}

func cmdJoin(args []string) error {
	if len(args) > 0 && args[0] == "handover" {
		return cmdHandover("join", args[1:])
	}
	fs := flag.NewFlagSet("join", flag.ExitOnError)
	c := addJoinFlags(fs)
	url, err := parseOneArg(fs, args)
	if err != nil {
		// Not repeated: it may be the join token.
		return errors.New("join: unexpected argument: give only the gateway URL and, before or after it, all the flags; the join token goes in SAFEPIT_JOIN_TOKEN")
	}
	if url == "" {
		url = os.Getenv("SAFEPIT_GATEWAY_URL")
	}
	if url == "" || *c.joinToken == "" {
		return errors.New("usage: SAFEPIT_JOIN_TOKEN=<token> sp join <gateway-url> (the URL may also come from SAFEPIT_GATEWAY_URL)")
	}
	if err := checkGatewayURL(url); err != nil {
		return err
	}
	if *c.shutdownTimeout < 0 {
		return fmt.Errorf("--shutdown-timeout %v: must not be negative (0 = don't wait)", *c.shutdownTimeout)
	}
	otel, err := c.otel.config()
	if err != nil {
		return err
	}
	return serve(app.Config{
		Role:                "node",
		DataDir:             *c.dataDir,
		Runtime:             *c.runtime,
		NoJailer:            *c.noJailer,
		NoTemplateSnapshots: *c.noSnapshots,
		NoFreePageReporting: *c.noReporting,
		FirecrackerDirectIO: *c.directIO,
		PortableCPU:         *c.portableCPU,
		OneCPUPerVM:         *c.oneCPU,
		BootTimeout:         *c.bootTimeout,
		RestoreConcurrency:  *c.restores,
		ReadyVMs:            *c.readyVMs,
		ReadyVMsMemory:      *c.readyMemory,
		LiveResizeVCPUs:     *c.liveVCPUs,
		LiveResizeMemory:    *c.liveMemory,
		EgressAllowPrivate:  *c.egressPriv,
		GatewayURL:          url,
		JoinToken:           *c.joinToken,
		AdvertiseURL:        *c.advertise,
		Listen:              *c.listen,
		NodeID:              *c.nodeID,
		Capacity:            *c.capacity,
		IdleTimeout:         *c.idle,
		HibernateAfter:      *c.hibernate,
		SharedCPU:           c.sharedCPU,
		Resources:           c.resources,
		EntryCheck:          *c.entryCheck,
		NodeLabels:          c.labels,
		Snapshots:           *c.snapshots,
		MetricsListen:       *c.metrics,
		Logger:              logger(*c.verbose),
		Telemetry:           otel,

		TemplateSnapshotsTrust: *c.shareTrust,
		TemplateSnapshotsSign:  *c.shareSign,
		Instance:               *c.instance,
		HandedOverFor:          *c.handedFor,
	}, stopLimit{commands: *c.shutdownTimeout}, func(a *app.App) {
		fmt.Fprintf(os.Stderr, "sp: node %s joined %s\n", a.Node.ID(), url)
	})
}
