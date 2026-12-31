package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/handover"
)

// `sp server handover <flags>` starts `sp server <flags>` in the place of the
// server that runs (app.Precede), and waits until it has it. It must not be the
// parent of the new server: systemd follows only a process of its own, so there
// is one more process between them, which ends at once.
//
//	sp server handover   waits for the answer
//	  └ the same         a session of its own; starts the server and ends
//	      └ sp server    the new server
//
// They are joined by a socket, fd 3 of the new one. It gets the answer, and its
// end before that has the new server give up.

// envHandover tells a process which step it is, as handoverStart in JSON.
const envHandover = "SAFEPIT_HANDOVER"

type handoverStart struct {
	Between bool            `json:"between,omitempty"`
	Options app.TakeOptions `json:"options"`
}

// handoverAnswer is what the new server says when it has the place, or can't.
type handoverAnswer struct {
	Error   string `json:"error,omitempty"`
	From    string `json:"from,omitempty"` // versions
	Version string `json:"version,omitempty"`
	PID     int    `json:"pid,omitempty"`
}

const handoverUsage = `usage: sp %[1]s handover [--allow-loss] [--end-old] [--settle-timeout 30s] <the flags of sp %[1]s>

Starts a new server with these flags in the place of the one that runs on the
same --data-dir. Sandboxes keep running, connections stay open: the old process
stays until the last of them ends. When something is in the way, the old server
goes on as before, and this command says what it was.

Under systemd run systemctl reload instead, which runs this command in the unit.

  --allow-loss       go on even if some sandboxes can't be handed over; they end
  --end-old          when two older processes still have connections open, end the
                     oldest and cut them
  --settle-timeout   how long to wait for what changes sandboxes at the moment
`

// cmdHandover is sp server handover and sp join handover: command is which.
func cmdHandover(command string, args []string) error {
	opt, rest, help, err := handoverFlags(args)
	if help {
		fmt.Fprintf(cliOut, handoverUsage, command)
		return nil
	}
	if err != nil {
		return err
	}
	return startSuccessor(append([]string{command}, rest...), opt)
}

// spCommand is this program with other arguments. Tests replace it.
var spCommand = func(args []string) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	c := exec.Command(exe, args...)
	c.Env = os.Environ()
	return c, nil
}

// handoverFlags takes the flags of the handover out of args: the others are the
// server's.
func handoverFlags(args []string) (opt app.TakeOptions, rest []string, help bool, err error) {
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			return opt, append(rest, args[i:]...), false, nil
		}
		name, value, given := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(args[i], "-"), "-"), "=")
		if !strings.HasPrefix(args[i], "-") {
			name = ""
		}
		switch name {
		case "h", "help":
			return opt, nil, true, nil
		case "allow-loss", "end-old":
			yes := true
			if given {
				if yes, err = strconv.ParseBool(value); err != nil {
					return opt, nil, false, fmt.Errorf("--%s %s: want true or false", name, value)
				}
			}
			if name == "end-old" {
				opt.EndOld = yes
			} else {
				opt.AllowLoss = yes
			}
		case "settle-timeout":
			if !given {
				if i++; i == len(args) {
					return opt, nil, false, errors.New("--settle-timeout needs a duration")
				}
				value = args[i]
			}
			if opt.SettleTimeout, err = time.ParseDuration(value); err != nil || opt.SettleTimeout <= 0 {
				return opt, nil, false, fmt.Errorf("--settle-timeout %s: want a duration, like 30s", value)
			}
		default:
			rest = append(rest, args[i])
		}
	}
	return opt, rest, false, nil
}

// startSuccessor runs sp with args as the successor of the server that runs, and
// returns once that is so.
func startSuccessor(args []string, opt app.TakeOptions) error {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return os.NewSyscallError("socketpair", err)
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	mine, its := os.NewFile(uintptr(fds[0]), "handover"), os.NewFile(uintptr(fds[1]), "handover")
	defer mine.Close()
	defer its.Close()
	step, err := json.Marshal(handoverStart{Between: true, Options: opt})
	if err != nil {
		return err
	}
	between, err := spCommand(args)
	if err != nil {
		return err
	}
	between.Env = append(between.Env, envHandover+"="+string(step))
	between.Stdout, between.Stderr, between.ExtraFiles = os.Stdout, os.Stderr, []*os.File{its}
	between.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = between.Run()
	its.Close()
	if err != nil {
		return fmt.Errorf("start the new server: %w", err)
	}
	var a handoverAnswer
	if err := json.NewDecoder(mine).Decode(&a); err != nil {
		return errors.New("the new server ended before it took over; the one that ran goes on")
	}
	if a.Error != "" {
		return errors.New(a.Error)
	}
	fmt.Fprintf(cliOut, "Safepit %s took over from %s (pid %d)\n", a.Version, a.From, a.PID)
	return nil
}

// successor is this process as the new server.
type successor struct {
	conn net.Conn
	opt  app.TakeOptions
}

// asSuccessor returns nil in a process that nobody started for a handover. The
// one between doesn't come back from it.
func asSuccessor() (*successor, error) {
	raw, ok := os.LookupEnv(envHandover)
	if !ok {
		return nil, nil
	}
	os.Unsetenv(envHandover) // no other process is for that
	var st handoverStart
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil, fmt.Errorf("%s: %w", envHandover, err)
	}
	f := os.NewFile(3, "handover")
	if st.Between {
		st.Between = false
		step, err := json.Marshal(st)
		if err != nil {
			return nil, err
		}
		next, err := spCommand(os.Args[1:])
		if err != nil {
			return nil, err
		}
		next.Env = append(next.Env, envHandover+"="+string(step))
		next.Stdout, next.Stderr, next.ExtraFiles = os.Stdout, os.Stderr, []*os.File{f}
		if err := next.Start(); err != nil {
			return nil, err
		}
		os.Exit(0)
	}
	defer f.Close()
	c, err := net.FileConn(f)
	if err != nil {
		return nil, fmt.Errorf("%s is only for sp server handover: %w", envHandover, err)
	}
	return &successor{conn: c, opt: st.Options}, nil
}

// precede says hello to the server that runs. The handover ends with ctx, and
// with the command that waits for it.
func (s *successor) precede(ctx context.Context, cfg app.Config) (*app.Predecessor, error) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		_, _ = io.Copy(io.Discard, s.conn)
		cancel()
	}()
	from, err := app.Precede(ctx, cfg, s.opt)
	if errors.Is(err, handover.ErrNoServer) {
		if names, _ := handover.Instances(cfg.DataDir); len(names) > 0 {
			return nil, fmt.Errorf("no server with this --instance or --role runs on %s, only: %s", cfg.DataDir, strings.Join(names, ", "))
		}
		return nil, fmt.Errorf("no server to take over from runs on %s: start one instead", cfg.DataDir)
	}
	return from, err
}

// answer tells the command that waits how it went. After an error this process
// ends here: the command says why.
func (s *successor) answer(from *app.Predecessor, err error) {
	a := handoverAnswer{Version: version, PID: os.Getpid()}
	if err != nil {
		a = handoverAnswer{Error: err.Error()}
	} else {
		a.From = from.Version()
	}
	_ = json.NewEncoder(s.conn).Encode(a)
	s.conn.Close()
	if err != nil {
		os.Exit(1)
	}
}

// serve runs a server or a node until a signal ends it or another process takes
// its place. started is called once it runs.
func serve(cfg app.Config, limit stopLimit, started func(*app.App)) error {
	ctx, now, stop := stopSignals()
	defer stop()
	s, err := asSuccessor()
	if err != nil {
		return err
	}
	if s != nil {
		if cfg.From, err = s.precede(ctx, cfg); err != nil {
			s.answer(nil, err)
		}
	}
	a, err := app.Start(ctx, cfg)
	if s != nil {
		s.answer(cfg.From, err)
	}
	if err != nil {
		return err
	}
	defer a.Close()
	if s == nil {
		if err := handover.Notify("READY=1"); err != nil {
			fmt.Fprintln(os.Stderr, "sp:", err)
		}
	}
	started(a)
	select {
	case <-ctx.Done():
		_ = handover.Notify("STOPPING=1")
		return stopApp(a, now, limit)
	case <-a.HandedOver():
		a.Retire(ctx)
		return nil
	}
}

// cmdServerStatus is sp server status.
func cmdServerStatus(args []string) error {
	fs := flag.NewFlagSet("server status", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "the data directory of the server or node")
	instance := fs.String("instance", "", "which server, when several run on the directory: its --instance, or its role")
	asJSON := fs.Bool("json", false, "print what the server answers")
	parseFlags(fs, args)
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	names := []string{*instance}
	if *instance == "" {
		var err error
		if names, err = handover.Instances(*dataDir); err != nil {
			return err
		}
		if len(names) == 0 {
			return fmt.Errorf("no server runs on %s", *dataDir)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	found := false
	for _, name := range names {
		raw, err := app.ReadStatus(ctx, *dataDir, name)
		if errors.Is(err, handover.ErrNoServer) && *instance == "" {
			continue // it did not end well, and left its socket
		}
		if err != nil {
			return err
		}
		found = true
		if *asJSON {
			fmt.Fprintln(cliOut, string(raw))
			continue
		}
		var st app.Status
		if err := json.Unmarshal(raw, &st); err != nil {
			return err
		}
		printServerStatus(cliOut, st)
	}
	if !found {
		return fmt.Errorf("no server runs on %s", *dataDir)
	}
	return nil
}

func printServerStatus(w io.Writer, st app.Status) {
	fmt.Fprintf(w, "Safepit %s (%s), pid %d, since %s\n", st.Version, st.Role, st.PID, st.Since.Local().Format(time.DateTime))
	if all := counts(st.Sandboxes); all != "" {
		fmt.Fprintf(w, "  sandboxes: %s\n", all)
	}
	for _, o := range st.Old {
		open := counts(o.Open)
		if open == "" {
			open = "only idle connections"
		}
		fmt.Fprintf(w, "  before it: %s, pid %d, still has open: %s", o.Version, o.PID, open)
		if !o.Until.IsZero() {
			fmt.Fprintf(w, " (at most until %s)", o.Until.Local().Format(time.DateTime))
		}
		fmt.Fprintln(w)
	}
	if st.Restart != "" {
		fmt.Fprintf(w, "  an upgrade needs a restart: %s\n", st.Restart)
	}
	for _, b := range st.Blockers {
		fmt.Fprintf(w, "  sandbox %s can't be handed over: %s\n", b.Sandbox, b.Reason)
	}
}

// counts is "2 exec, 1 tunnel".
func counts(m map[string]int) string {
	var parts []string
	for k, n := range m {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, k))
		}
	}
	slices.Sort(parts)
	return strings.Join(parts, ", ")
}
