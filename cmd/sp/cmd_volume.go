package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const volumeUsage = "usage: sp volume create|ls|resize|rm (sp volume <command> -h for flags)"

// cmdVolume is about the disks that outlive sandboxes.
func cmdVolume(args []string) error {
	if len(args) == 0 {
		return errors.New(volumeUsage)
	}
	switch args[0] {
	case "create":
		return cmdVolumeCreate(args[1:])
	case "ls":
		return cmdVolumeLs(args[1:])
	case "resize":
		return cmdVolumeResize(args[1:])
	case "rm":
		return cmdVolumeRm(args[1:])
	case "-h", "--help", "help":
		fmt.Fprintln(cliErr, volumeUsage)
		return nil
	}
	return fmt.Errorf("unknown volume command %q\n%s", args[0], volumeUsage)
}

func cmdVolumeCreate(args []string) error {
	const use = "usage: sp volume create <name> --size SIZE [--json] [--url URL]"
	return volumeSize("volume create", use, args,
		"Makes an empty disk that outlives sandboxes. sp create --volume NAME:/data mounts it.",
		"Prints its id.")
}

func cmdVolumeResize(args []string) error {
	const use = "usage: sp volume resize <name> --size SIZE [--json] [--url URL]"
	return volumeSize("volume resize", use, args,
		"Makes a volume bigger, never smaller. No sandbox may have it meanwhile: delete the",
		"sandbox, resize, and create another with the volume. Prints its id.")
}

// volumeSize is create or resize: both take a volume and a size.
func volumeSize(name, use string, args []string, about ...string) error {
	fs, urlFlag := apiFlags(name, use, about...)
	size := 0
	fs.Func("size", "size, in MiB or like 512M or 20G", func(s string) (err error) {
		size, err = parseMiB(s)
		return err
	})
	jsonOut := fs.Bool("json", false, "print the volume as JSON")
	ref, done, err := oneArg(fs, args, use)
	if done || err != nil {
		return err
	}
	if size == 0 {
		return errors.New("--size is required\n" + use)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	var v proto.Volume
	if name == "volume create" {
		v, err = c.CreateVolume(context.Background(), proto.CreateVolumeRequest{Name: ref, SizeMiB: size})
	} else {
		v, err = c.ResizeVolume(context.Background(), ref, size)
	}
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		return writeJSON(cliOut, v)
	}
	_, err = fmt.Fprintln(cliOut, sanitizeCell(v.ID))
	return err
}

func cmdVolumeLs(args []string) error {
	const use = "usage: sp volume ls [--json | -q] [--url URL]"
	fs, urlFlag := apiFlags("volume ls", use, "Lists your volumes, and the sandbox that has each.")
	jsonOut := fs.Bool("json", false, "print the volumes as JSON")
	quiet := fs.Bool("q", false, "print only the names, one per line")
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(use)
	}
	if *jsonOut && *quiet {
		return errors.New("choose one of --json and -q")
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	list, err := c.ListVolumes(context.Background())
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		return writeJSON(cliOut, list)
	}
	if *quiet {
		for _, v := range list {
			if _, err := fmt.Fprintln(cliOut, sanitizeCell(v.Name)); err != nil {
				return err
			}
		}
		return nil
	}
	now := time.Now()
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATE\tSIZE\tSANDBOX\tNODE\tAGE")
	for _, v := range list {
		fmt.Fprintf(tw, "%s\t%s\t%d MiB\t%s\t%s\t%s\n", sanitizeCell(v.Name), sanitizeCell(v.State), v.SizeMiB,
			sanitizeCell(cmp.Or(v.SandboxID, "-")), sanitizeCell(v.NodeID), humanDuration(now.Sub(v.CreatedAt)))
	}
	return tw.Flush()
}

func cmdVolumeRm(args []string) error {
	const use = "usage: sp volume rm [--url URL] <name>..."
	fs, urlFlag := apiFlags("volume rm", use, "Deletes volumes with all their files, for good. One that a sandbox has is refused.")
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New(use)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range fs.Args() {
		if err := c.DeleteVolume(context.Background(), name); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", sanitizeCell(name), cliError(base, err)))
			continue
		}
		if _, err := fmt.Fprintln(cliOut, sanitizeCell(name)); err != nil {
			return err
		}
	}
	return errors.Join(errs...)
}

// parseVolumes reads the values of --volume, each NAME:/PATH.
func parseVolumes(given []string) ([]proto.VolumeMount, error) {
	var out []proto.VolumeMount
	for _, s := range given {
		name, path, ok := strings.Cut(s, ":")
		if !ok || name == "" {
			return nil, fmt.Errorf("--volume: want NAME:/PATH, such as site-1:/data")
		}
		if err := proto.CheckVolumePath(path); err != nil {
			return nil, fmt.Errorf("--volume %s: %w", sanitizeCell(name), err)
		}
		out = append(out, proto.VolumeMount{Volume: name, Path: path})
	}
	if len(out) > proto.MaxSandboxVolumes {
		return nil, fmt.Errorf("--volume: a sandbox can have %d", proto.MaxSandboxVolumes)
	}
	return out, nil
}
