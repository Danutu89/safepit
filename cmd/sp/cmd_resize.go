package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const resizeUsage = "usage: sp resize <id> [--vcpus N] [--memory SIZE] [--disk SIZE] [--revert-after TIME | --restart] [--no-wait] [--url URL]"

// sizeFlags adds --vcpus, --memory and --disk to fs. about goes before what each
// one says.
func sizeFlags(fs *flag.FlagSet, about string, vcpus, memoryMiB, diskMiB *int) {
	fs.Func("vcpus", about+"virtual CPUs", func(s string) (err error) {
		if *vcpus, err = strconv.Atoi(s); err != nil || *vcpus < 1 {
			return errors.New("want a number, at least 1")
		}
		return nil
	})
	fs.Func("memory", about+"memory, in MiB or like 512M or 2G", func(s string) (err error) {
		*memoryMiB, err = parseMiB(s)
		return err
	})
	fs.Func("disk", about+"disk, in MiB or like 20G", func(s string) (err error) {
		*diskMiB, err = parseMiB(s)
		return err
	})
}

func cmdResize(args []string) error {
	fs := cliFlagSet("resize")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	var req proto.ResizeRequest
	sizeFlags(fs, "", &req.VCPUs, &req.MemoryMiB, &req.DiskMiB)
	fs.BoolVar(&req.Restart, "restart", false, "end the programs of the sandbox and start it again in its new size, with all of its files")
	fs.Func("revert-after", "the CPUs and memory are for a while, from 1m to 24h: after that the sandbox gets its own back, once it needs no more", func(s string) error {
		d, err := time.ParseDuration(s)
		if req.RevertAfterSec = int(d / time.Second); err != nil || req.RevertAfterSec < proto.MinRevertAfterSec || req.RevertAfterSec > proto.MaxRevertAfterSec {
			return errors.New("want a time from 1m to 24h, such as 15m")
		}
		return nil
	})
	noWait := fs.Bool("no-wait", false, "with --restart: return once it has started")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, resizeUsage)
		fmt.Fprintln(cliErr, "Changes the size of a sandbox and keeps its files. A bigger disk is there at once.")
		fmt.Fprintln(cliErr, "CPUs, memory and a smaller disk wait for the next restart: --restart does it now. A server")
		fmt.Fprintln(cliErr, "with --live-resize-vcpus-max or --live-resize-memory-max may change CPUs and memory at once,")
		fmt.Fprintln(cliErr, "and there --revert-after makes a sandbox larger only for a build: its programs go on through both.")
		cliPrintDefaults(fs)
	}
	id, err := parseOneArg(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New(resizeUsage)
	}
	if req == (proto.ResizeRequest{}) {
		return errors.New("nothing to change: give at least one of --vcpus, --memory, --disk, --restart, --revert-after")
	}
	if req.Restart && req.RevertAfterSec != 0 {
		return errors.New("--revert-after is for a size that needs no restart: leave out one of the two")
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx := context.Background()
	sb, err := c.ResizeSandbox(ctx, id, req)
	if err != nil {
		return cliError(base, err)
	}
	if !req.Restart {
		sayResized(sb)
		return nil
	}
	if *noWait {
		return nil
	}
	return waitRebuild(ctx, base, c, sb)
}

// sayResized tells what size a sandbox has, and which one waits.
func sayResized(sb proto.Sandbox) {
	id := sanitizeCell(sb.ID)
	if sb.Size != nil {
		fmt.Fprintf(cliErr, "%s has %s\n", id, sizeText(*sb.Size))
	}
	if sb.NextSize != nil {
		fmt.Fprintf(cliErr, "After a restart: %s. To restart it now: sp resize %s --restart\n", sizeText(*sb.NextSize), id)
	}
	if sb.SizeRevert != nil {
		fmt.Fprintf(cliErr, "It gets back %s\n", revertText(*sb.SizeRevert, time.Now()))
	}
}

// revertText says what a sandbox gets back, and when.
func revertText(r proto.SizeRevert, now time.Time) string {
	text := fmt.Sprintf("%d vCPUs and %d MiB of memory ", r.VCPUs, r.MemoryMiB)
	if now.Before(r.At) {
		return text + "after " + r.At.Local().Format("15:04") + ", once it needs no more"
	}
	why := map[string]string{proto.RevertWaitsCPU: "it has less for its CPUs to do", proto.RevertWaitsMemory: "its memory fits",
		proto.RevertWaitsCommand: "the command that runs is done"}[r.WaitsFor]
	return text + "once " + cmp.Or(why, "it needed no more for a minute")
}

func sizeText(s proto.Size) string {
	return fmt.Sprintf("%d vCPUs, %d MiB of memory, %d MiB of disk", s.VCPUs, s.MemoryMiB, s.DiskMiB)
}
