package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func cmdOwner(args []string) error {
	const use = "usage: sp owner ls | set <owner> [limits] [--default T | --default-snapshot S] | suspend <owner> --reason R | resume <owner> [--data-dir …] [--store …]"
	if len(args) == 0 {
		return errors.New(use)
	}
	if isHelp(args[0]) {
		fmt.Fprintln(cliErr, use)
		return nil
	}
	switch args[0] {
	case "ls":
		return cmdOwnerList(args[1:])
	case "set":
		return cmdOwnerSet(args[1:])
	case "suspend", "resume":
		return cmdOwnerSuspend(args[0], args[1:])
	default:
		return fmt.Errorf("unknown owner command %q (want ls, set, suspend or resume)", args[0])
	}
}

// ownerStore has the flags of a command that changes one owner.
func ownerStore(what string) (fs *flag.FlagSet, open func() (store.Store, error)) {
	fs = flag.NewFlagSet("owner "+what, flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory (default $SAFEPIT_DATA_DIR or ~/.safepit)")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	return fs, func() (store.Store, error) { return openKeyStore(*dataDir, *dsn, what != "ls") }
}

func cmdOwnerList(args []string) error {
	fs, open := ownerStore("ls")
	parseFlags(fs, args)
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	tw := tabwriter.NewWriter(cliOut, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "OWNER\tSANDBOXES\tSTORAGE\tLIMITS\tDEFAULT\tSUSPENDED")
	p := store.OwnerPage{Limit: 500}
	for {
		list, err := st.ListOwners(ctx, p)
		if err != nil {
			return err
		}
		for _, o := range list {
			u, err := st.UseOfOwner(ctx, o.ID)
			if err != nil {
				return err
			}
			suspended := "-"
			if sus := o.Suspension; sus != nil {
				suspended = sus.Since.UTC().Format(time.RFC3339) + ": " + sus.Reason
			}
			fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%s\n", sanitizeCell(o.ID), u.Sandboxes, mebibytes(u.SnapshotBytes+u.AsleepBytes),
				ownerLimits(o.Limits)+startsBlockedText(o)+cpuLimitedText(o), sanitizeCell(ownerDefaultText(o)), sanitizeCell(suspended))
		}
		if len(list) < p.Limit {
			return tw.Flush()
		}
		p.After = list[len(list)-1].ID
	}
}

// ownerLimit is a limit as sp owner set takes it.
type ownerLimit struct {
	flag, about string
	field       func(*store.OwnerLimits) **int
	parse       func(string) (int, error)
}

func countLimit(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, errors.New("want a number, none or unset")
	}
	return n, nil
}

func storageLimit(s string) (int, error) {
	if s == "0" {
		return 0, nil
	}
	return parseMiB(s)
}

var ownerLimitFlags = []ownerLimit{
	{"max-sandboxes", "live sandboxes at once, paused ones too", func(l *store.OwnerLimits) **int { return &l.MaxSandboxes }, countLimit},
	{"max-own-sandboxes", "those of them on nodes of its own, which --max-sandboxes then doesn't count", func(l *store.OwnerLimits) **int { return &l.MaxOwnSandboxes }, countLimit},
	{"max-vcpus", "virtual CPUs of one sandbox", func(l *store.OwnerLimits) **int { return &l.MaxVCPUsPerSandbox }, countLimit},
	{"max-memory", "memory of one sandbox, in MiB or like 8G", func(l *store.OwnerLimits) **int { return &l.MaxMemoryMiBPerSandbox }, parseMiB},
	{"max-disk", "disk of one sandbox, in MiB or like 40G", func(l *store.OwnerLimits) **int { return &l.MaxDiskMiBPerSandbox }, parseMiB},
	{"max-storage", "snapshots and hibernated sandboxes together, in MiB or like 100G", func(l *store.OwnerLimits) **int { return &l.MaxStorageMiB }, storageLimit},
	{"max-snapshots", "snapshots", func(l *store.OwnerLimits) **int { return &l.MaxSnapshots }, countLimit},
	{"max-requests", "requests to the sandboxes at the same moment", func(l *store.OwnerLimits) **int { return &l.MaxRequests }, countLimit},
	{"max-nodes", "nodes of its own", func(l *store.OwnerLimits) **int { return &l.MaxNodes }, countLimit},
	{"max-starts-minute", "creates and forks in a minute", startLimit(func(l *proto.StartLimits) **int { return &l.Minute }), countLimit},
	{"max-starts-hour", "creates and forks in an hour", startLimit(func(l *proto.StartLimits) **int { return &l.Hour }), countLimit},
	{"max-starts-day", "creates and forks in a day (UTC)", startLimit(func(l *proto.StartLimits) **int { return &l.Day }), countLimit},
}

// startLimit is a field of MaxStarts, which it gives limits that have none. It
// changes no copy of them.
func startLimit(field func(*proto.StartLimits) **int) func(*store.OwnerLimits) **int {
	return func(l *store.OwnerLimits) **int {
		var starts proto.StartLimits
		if l.MaxStarts != nil {
			starts = *l.MaxStarts
		}
		l.MaxStarts = &starts
		return field(&starts)
	}
}

func ownerLimits(l store.OwnerLimits) string {
	var out []string
	for _, f := range ownerLimitFlags {
		if v := *f.field(&l); v != nil {
			value := strconv.Itoa(*v)
			if *v == store.NoLimit {
				value = "none"
			}
			out = append(out, f.flag+"="+value)
		}
	}
	out = append(out, ownerTimes(l)...)
	return cmp.Or(strings.Join(out, " "), "-")
}

// startsBlockedText is for the owners that may start nothing, which only the
// admin API decides.
func startsBlockedText(o store.Owner) string {
	if o.StartsBlocked == nil {
		return ""
	}
	return " starts-blocked=" + o.StartsBlocked.Code
}

func cpuLimitedText(o store.Owner) string {
	l := o.CPULimited(time.Now())
	if l == nil {
		return ""
	}
	return " cpu-limited-until=" + l.Until.Local().Format("2006-01-02T15:04")
}

// defaultSizeFlags adds the size of the default to fs.
func defaultSizeFlags(fs *flag.FlagSet, d *proto.OwnerDefault) {
	fs.Func("default-vcpus", "virtual CPUs of a sandbox that starts from the default and asks for no size", func(s string) (err error) {
		if d.VCPUs, err = strconv.Atoi(s); err != nil || d.VCPUs < 1 {
			return errors.New("want a number, at least 1")
		}
		return nil
	})
	for name, f := range map[string]struct {
		what string
		to   *int
	}{"default-memory": {"its memory", &d.MemoryMiB}, "default-disk": {"its disk", &d.DiskMiB}} {
		fs.Func(name, f.what+", in MiB or like 8G", func(s string) (err error) {
			*f.to, err = parseMiB(s)
			return err
		})
	}
}

func ownerDefaultText(o store.Owner) string {
	text := cmp.Or(o.DefaultTemplate, o.DefaultSnapshot, "-")
	for _, p := range []struct {
		n    int
		unit string
	}{{o.DefaultSize.VCPUs, " vCPUs"}, {o.DefaultSize.MemoryMiB, " MiB memory"}, {o.DefaultSize.DiskMiB, " MiB disk"}} {
		if p.n != 0 {
			text += ", " + strconv.Itoa(p.n) + p.unit
		}
	}
	return text
}

func cmdOwnerSet(args []string) error {
	fs, open := ownerStore("set")
	changes := map[string]*int{}
	for _, f := range ownerLimitFlags {
		fs.Func(f.flag, f.about+"; none = no limit, unset = that of the server", func(s string) error {
			switch s {
			case "none":
				no := store.NoLimit
				changes[f.flag] = &no
			case "unset":
				changes[f.flag] = nil
			default:
				n, err := f.parse(s)
				if err != nil {
					return err
				}
				changes[f.flag] = &n
			}
			return nil
		})
	}
	var times []func(*store.OwnerLimits)
	ownerTimeFlags(fs, &times)
	ownerCPUFlag(fs, &times)
	ownerEgressFlag(fs, &times)
	template := fs.String("default", "", "template that sandboxes start from when a create names none; empty = that of the server")
	snapshot := fs.String("default-snapshot", "", "or a snapshot of the owner, by name or id")
	var size proto.OwnerDefault
	defaultSizeFlags(fs, &size)
	id, err := parseOneArg(fs, args)
	if err != nil {
		return err
	}
	var req proto.UpdateOwnerRequest
	named := false // or only another size for what is the default already
	fs.Visit(func(f *flag.Flag) {
		named = named || f.Name == "default" || f.Name == "default-snapshot"
	})
	if named || size != (proto.OwnerDefault{}) {
		size.Template, size.Snapshot = *template, *snapshot
		req.Default = &size
	}
	if id == "" || len(changes)+len(times) == 0 && req.Default == nil {
		return errors.New("usage: sp owner set <owner> [--max-sandboxes N] [--max-own-sandboxes N] [--max-vcpus N] [--max-memory SIZE] [--max-disk SIZE] [--max-storage SIZE] [--max-snapshots N] [--max-requests N] [--max-nodes N] [--max-starts-minute N] [--max-starts-hour N] [--max-starts-day N] [--idle-pause LEAST..MOST] [--max-run START..MOST] [--cpu shared] [--default T | --default-snapshot S] [--default-vcpus N] [--default-memory SIZE] [--default-disk SIZE] [--data-dir …] [--store …]")
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	if len(changes)+len(times) > 0 {
		// The API replaces all of them; here the others stay.
		o, err := st.GetOwner(ctx, id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		for _, f := range ownerLimitFlags {
			if v, ok := changes[f.flag]; ok {
				*f.field(&o.Limits) = v
			}
		}
		for _, change := range times {
			change(&o.Limits)
		}
		if s := o.Limits.MaxStarts; s != nil && *s == (proto.StartLimits{}) {
			o.Limits.MaxStarts = nil
		}
		l := proto.OwnerLimits(o.Limits)
		req.Limits = &l
	}
	if req.Default != nil && !named {
		o, err := st.GetOwner(ctx, id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		size.Template, size.Snapshot = o.DefaultTemplate, o.DefaultSnapshot
		size.VCPUs = cmp.Or(size.VCPUs, o.DefaultSize.VCPUs)
		size.MemoryMiB = cmp.Or(size.MemoryMiB, o.DefaultSize.MemoryMiB)
		size.DiskMiB = cmp.Or(size.DiskMiB, o.DefaultSize.DiskMiB)
	}
	o, err := gateway.ChangeOwner(ctx, st, id, req)
	if err != nil {
		return fmt.Errorf("owner set: %w", err)
	}
	fmt.Fprintf(cliOut, "owner: %s\nlimits: %s\ndefault: %s\n", sanitizeCell(o.ID), ownerLimits(o.Limits), sanitizeCell(ownerDefaultText(o)))
	return nil
}

// cmdOwnerSuspend is sp owner suspend and sp owner resume. The gateways of the
// store see it at once, and tell the nodes within seconds.
func cmdOwnerSuspend(what string, args []string) error {
	fs, open := ownerStore(what)
	var reason *string
	usage := "usage: sp owner resume <owner> [--data-dir …] [--store …]"
	if what == "suspend" {
		reason = fs.String("reason", "", "why; the owner's clients see it")
		usage = "usage: sp owner suspend <owner> --reason R [--data-dir …] [--store …]"
	}
	id, err := parseOneArg(fs, args)
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New(usage)
	}
	if reason != nil {
		if err := gateway.CheckSuspendReason(*reason); err != nil {
			return fmt.Errorf("owner suspend: --%w", err)
		}
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	if reason != nil {
		// A mistyped name must not look like a suspension.
		if _, err = st.GetOwner(ctx, id); err == nil {
			_, err = st.SuspendOwner(ctx, id, *reason, time.Now())
		}
	} else {
		_, err = st.ResumeOwner(ctx, id, time.Now())
	}
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("owner %s: no owner %q in this store (see `sp owner ls`)", what, id)
	}
	if err != nil {
		return err
	}
	if reason != nil {
		fmt.Fprintf(cliOut, "suspended %s; its sandboxes go to sleep within seconds\n", sanitizeCell(id))
	} else {
		fmt.Fprintf(cliOut, "%s is not suspended any more; its sandboxes wake with the next call\n", sanitizeCell(id))
	}
	return nil
}
