package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"

	"github.com/Danutu89/safepit/internal/proto"
)

const resizeUsage = "usage: sp resize <id> [--vcpus N] [--memory SIZE] [--disk SIZE] [--restart] [--no-wait] [--url URL]"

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
	noWait := fs.Bool("no-wait", false, "with --restart: return once it has started")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, resizeUsage)
		fmt.Fprintln(cliErr, "Changes the size of a sandbox and keeps its files. A bigger disk is there at once.")
		fmt.Fprintln(cliErr, "CPUs, memory and a smaller disk wait for the next restart: --restart does it now. A server")
		fmt.Fprintln(cliErr, "with --live-resize-vcpus-max or --live-resize-memory-max may change CPUs and memory at once.")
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
		return errors.New("nothing to change: give at least one of --vcpus, --memory, --disk, --restart")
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
}

func sizeText(s proto.Size) string {
	return fmt.Sprintf("%d vCPUs, %d MiB of memory, %d MiB of disk", s.VCPUs, s.MemoryMiB, s.DiskMiB)
}
