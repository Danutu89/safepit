// Command guest-agent runs inside every sandbox. Build it static:
//
//	CGO_ENABLED=0 GOOS=linux go build -o guest-agent ./cmd/guest-agent
//
// In a Firecracker VM /sbin/safepit-init (cmd/guest-init) is PID 1 and runs it with
// --init-child. In an image without that, the agent is also PID 1
// (init=/sbin/guest-agent): it mounts /proc, /sys, /dev, /dev/pts, /dev/shm and
// /run, sets the hostname, brings up loopback, then runs itself with --init-child.
//
// That child listens on vsock (control 10000, preview 10002) and runs the egress
// forwarder on 127.0.0.1:3128 -> vsock 2:10001, which connections made without the
// proxy variables go through too. In dev it listens on Unix sockets. The HTTP/JSON
// protocol is the same.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/transport"
	"github.com/Danutu89/safepit/internal/version"
)

func main() {
	control := flag.String("control", "vsock:10000", "control API address (vsock:PORT | unix:PATH | tcp:HOST:PORT)")
	preview := flag.String("preview", "vsock:10002", "preview address, \"\" to disable")
	root := flag.String("root", "/", "filesystem root seen by the file API")
	workdir := flag.String("workdir", "", "default cwd for exec (default: root)")
	stateDir := flag.String("state-dir", "", "background process logs (default: temp dir)")
	egressListen := flag.String("egress-listen", "", `egress forwarder listen address, e.g. "tcp:127.0.0.1:3128" ("" = off; on by default in init mode)`)
	egressUpstream := flag.String("egress-upstream", "vsock:2:10001", "egress forwarder upstream address (vsock:CID:PORT)")
	initMode := flag.Bool("init", false, "run as PID 1 init companion (auto-enabled on a bare kernel boot: pid == 1 and no /proc yet)")
	initChild := flag.Bool("init-child", false, "internal: run the agent child of the init companion")
	containerChild := flag.Bool("container-child", false, "internal: run the agent child of a container's PID 1")
	sharedHost := flag.Bool("shared-host", false, "the agent runs directly on a machine that outlives the sandbox: also end what finished commands left running")
	hostname := flag.String("hostname", "sandbox", "hostname in init mode (overridden by kernel cmdline safepit.hostname=)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("guest-agent", version.Version)
		return
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	// PID 1 does not serve HTTP itself: it prepares the VM and re-execs the
	// agent child with --init-child.
	runInit, inVM := initDecision(*initMode, *initChild, os.Getpid(), procIsMounted())
	if runInit {
		err := guest.RunInit(guest.InitConfig{Hostname: *hostname, Args: os.Args[1:], Logger: log})
		if err != nil {
			log.Error("init", "err", err)
			os.Exit(1)
		}
		return
	}
	if os.Getpid() == 1 && !inVM && !*containerChild {
		// A container's entrypoint: orphaned processes are re-parented here,
		// and nobody else would reap them.
		code, err := guest.RunContainerInit(guest.InitConfig{Args: os.Args[1:], Logger: log})
		if err != nil {
			log.Error("init", "err", err)
		}
		os.Exit(code)
	}
	if percent, ok := gcPercent(inVM, os.LookupEnv); ok {
		debug.SetGCPercent(percent)
	}
	if inVM && !flagWasSet("egress-listen") {
		*egressListen = "tcp:127.0.0.1:3128"
	}

	cfg := guest.Config{Root: *root, Workdir: *workdir, StateDir: *stateDir, System: inVM, SharedHost: *sharedHost, Locked: inVM && guest.TemplateBoot(),
		// Like a VM, a container has the whole filesystem to itself.
		SystemTrust: *root == "/" && (inVM || *containerChild),
		SwitchUser:  *root == "/" && (inVM || *containerChild)}
	if *egressListen != "" {
		if !strings.HasPrefix(*egressListen, "tcp:") {
			log.Error("egress-listen: want tcp:HOST:PORT", "addr", *egressListen)
			os.Exit(1)
		}
		ln, err := transport.Listen(*egressListen)
		if err != nil {
			log.Error("egress-listen", "addr", *egressListen, "err", err)
			os.Exit(1)
		}
		upstream := *egressUpstream
		dial := func(ctx context.Context) (net.Conn, error) { return transport.Dial(ctx, upstream) }
		fwd := guest.NewEgressForwarder(ln, dial)
		defer fwd.Close()
		cfg.Env = guest.EgressEnv("http://"+ln.Addr().String(), os.LookupEnv)
		log.Info("egress forwarder listening", "addr", ln.Addr().String(), "upstream", upstream)
		if inVM {
			// Programs that ignore the variables, or lost them (sudo, su -).
			t, err := guest.StartTransparentEgress(dial)
			if err != nil {
				log.Warn("transparent egress is off: programs reach the outside only through HTTP_PROXY", "err", err)
			} else {
				defer t.Close()
				if err := guest.UseTransparentDNS("/etc/resolv.conf"); err != nil {
					log.Warn("transparent egress: programs without HTTP_PROXY can't look names up", "err", err)
				}
			}
		}
	}

	if inVM {
		if err := guest.MountToolchain(); err != nil {
			log.Warn("the shared toolchain of the template is not as it should be", "err", err)
		}
		if err := guest.LockProgram(); err != nil {
			log.Warn("a sandbox that runs out of memory may not answer", "err", err)
		}
	}

	srv, err := guest.New(cfg)
	if err != nil {
		log.Error("init", "err", err)
		os.Exit(1)
	}
	var servers []*http.Server
	serve := func(addr string, h http.Handler) {
		ln, err := transport.Listen(addr)
		if err != nil {
			log.Error("listen", "addr", addr, "err", err)
			os.Exit(1)
		}
		hs := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, hs)
		go func() {
			if err := hs.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Error("serve", "addr", addr, "err", err)
				os.Exit(1)
			}
		}()
		log.Info("listening", "addr", addr)
	}
	serve(*control, srv.ControlHandler())
	if *preview != "" {
		serve(*preview, srv.PreviewHandler())
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, hs := range servers {
		hs.Shutdown(shutdown)
	}
	srv.Close()
}

// gcPercent is how much the heap of the agent in a VM may grow before it is
// collected. That heap is small, so collecting it is cheap, and what it leaves
// behind is in every snapshot of the VM. GOGC in the environment wins.
func gcPercent(inVM bool, lookup func(string) (string, bool)) (percent int, ok bool) {
	if v, _ := lookup("GOGC"); v != "" || !inVM {
		return 0, false
	}
	return 25, true
}

// initDecision decides how the agent starts: runInit (PID 1 companion) and
// inVM (VM agent: system sync and the default vsock egress forwarder).
//
// Auto-enabling init on pid == 1 alone is wrong outside Firecracker: in a
// gVisor or Docker container pid 1 is the entrypoint with /proc already
// mounted, and treating it as init would expect a vsock, enable host-clock
// sync and power the container off on exit. So auto-init requires pid == 1
// AND /proc not mounted yet (/proc/self missing), i.e. a bare kernel boot.
// Explicit --init still forces init mode.
func initDecision(initFlag, initChild bool, pid int, procMounted bool) (runInit, inVM bool) {
	if initChild {
		// Re-exec'd by our init companion: run as the VM agent.
		return false, true
	}
	if initFlag {
		return true, true
	}
	if pid == 1 && !procMounted {
		return true, true
	}
	return false, false
}

// procIsMounted reports whether /proc is mounted; a bare kernel boot has no
// /proc/self until the init companion mounts proc.
func procIsMounted() bool {
	_, err := os.Stat("/proc/self")
	return err == nil
}

func flagWasSet(name string) bool {
	set := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}
