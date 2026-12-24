package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/Danutu89/safepit/internal/doctor"
)

func doctorUsage() {
	fmt.Fprint(os.Stderr, `usage: sp doctor [--json] [--data-dir D] [--runtime auto|firecracker|gvisor|local] [--no-jailer]

Checks this host for a usable production runtime (Firecracker or gVisor):
KVM, binaries, the jailer, vhost-vsock, cgroups v2, data directory, reflink
support and the kernel/rootfs template. Run it as the user that
sp server or sp join runs as (root). --no-jailer (env $SAFEPIT_NO_JAILER) is for a node that runs
Firecracker without its jailer. Read-only. Exit 0 when a production runtime is
usable, 1 otherwise, 2 on usage errors.
`)
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "machine-readable JSON report")
	dataDir := fs.String("data-dir", defaultDataDir(), "state, templates and kernel directory")
	rt := fs.String("runtime", "auto", "runtime to check: auto | firecracker | gvisor | local")
	noJailerEnv, _ := strconv.ParseBool(os.Getenv("SAFEPIT_NO_JAILER"))
	noJailer := fs.Bool("no-jailer", noJailerEnv, "the node runs Firecracker without its jailer")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			doctorUsage()
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "sp doctor: %v\n", err)
		doctorUsage()
		os.Exit(2)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "sp doctor: unexpected argument %q\n", fs.Arg(0))
		doctorUsage()
		os.Exit(2)
	}
	switch *rt {
	case "auto", "firecracker", "gvisor", "local":
	default:
		fmt.Fprintf(os.Stderr, "sp doctor: unknown runtime %q (auto | firecracker | gvisor | local)\n", *rt)
		doctorUsage()
		os.Exit(2)
	}
	rep := doctor.Run(doctor.NewProbe(), doctor.Options{DataDir: *dataDir, Runtime: *rt, NoJailer: *noJailer})
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		printDoctorReport(os.Stdout, rep)
	}
	if !rep.Usable {
		os.Exit(1)
	}
	return nil
}

func printDoctorReport(w io.Writer, rep doctor.Report) {
	mode := "no production runtime usable"
	if rep.Usable {
		mode = "production runtime ready"
	}
	fmt.Fprintf(w, "sp doctor  requested=%s selected=%s  (%s)\n", rep.Requested, rep.Selected, mode)
	for _, c := range rep.Checks {
		fmt.Fprintf(w, "  [%-4s] %-12s %s\n", c.Status, c.Name, c.Detail)
		if c.Fix != "" {
			fmt.Fprintf(w, "         %-12s fix: %s\n", "", c.Fix)
		}
	}
	if rep.Usable {
		fmt.Fprintf(w, "result: OK - runtime %q is usable\n", rep.Selected)
	} else {
		fmt.Fprintf(w, "result: NOT USABLE - %s\n", mode)
	}
}
