package main

import (
	"cmp"
	"context"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

const statusUsage = "usage: sp status [--json] [--url URL] <id>"

// sandboxStatus is what `sp status --json` prints: the sandbox as the API has
// it, with its jobs. Jobs is null when they were not asked for.
type sandboxStatus struct {
	proto.Sandbox
	Jobs []proto.Process `json:"jobs"`
}

func cmdStatus(args []string) error {
	fs, urlFlag := apiFlags("status", statusUsage,
		"Shows one sandbox: its state, template, size and expiry, and the jobs that run in it.",
		"It does not wake a paused sandbox, whose jobs are not listed.")
	jsonOut := fs.Bool("json", false, "print the sandbox as JSON, with its jobs")
	id, done, err := oneArg(fs, args, statusUsage)
	if done || err != nil {
		return err
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx := context.Background()
	sb, err := c.GetSandbox(ctx, id)
	if err != nil {
		return cliError(base, err)
	}
	st := sandboxStatus{Sandbox: sb}
	if sb.State == proto.StateRunning { // asking another one would wake it
		if st.Jobs, err = runningJobs(ctx, c, sb.ID); err != nil {
			fmt.Fprintf(cliErr, "sp: its jobs can't be listed: %v\n", cliError(base, err))
		}
	}
	if *jsonOut {
		return writeJSON(cliOut, st)
	}
	return printStatus(st, time.Now())
}

func runningJobs(ctx context.Context, c *client.Client, id string) ([]proto.Process, error) {
	list, err := c.ListProcesses(ctx, id)
	if err != nil {
		return nil, err
	}
	out := []proto.Process{}
	for _, p := range list {
		if p.Running {
			out = append(out, p)
		}
	}
	return out, nil
}

func printStatus(st sandboxStatus, now time.Time) error {
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', 0)
	row := func(name, value string) {
		if value != "" {
			fmt.Fprintf(tw, "%s\t%s\n", name, sanitizeCell(value))
		}
	}
	state := st.State
	switch why := st.StateReason; {
	case why != "":
		state += ": " + why
	case st.State == proto.StatePaused || st.State == proto.StateHibernated:
		if st.PauseReason == proto.PausedByUser {
			state += " by a client: sp resume " + st.ID + " lets it go on"
		} else {
			state += ": the next command wakes it"
		}
	}
	row("id", st.ID)
	row("name", st.Name)
	row("state", state)
	row("template", st.Template)
	if st.Size != nil {
		row("size", sizeText(*st.Size))
	}
	if l := st.CPULimit; l != nil {
		why := map[string]string{proto.CPUBusyServer: "its server is busy", proto.CPUConstantUse: "a sandbox of its owner used all of its CPU for too long"}[l.Reason]
		row("vCPUs now", fmt.Sprintf("%g until %s at the latest: %s", l.VCPUs, l.Until.Local().Format("2006-01-02 15:04"), cmp.Or(why, l.Reason)))
	}
	if st.NextSize != nil {
		row("next size", sizeText(*st.NextSize)+", after a restart: sp resize "+st.ID+" --restart")
	}
	if st.SizeRevert != nil {
		row("gets back", revertText(*st.SizeRevert, now))
	}
	row("node", st.NodeID)
	row("age", humanDuration(now.Sub(st.CreatedAt)))
	expires := "never"
	if st.ExpiresAt != nil {
		expires = humanUntil(st.ExpiresAt.Sub(now))
	}
	row("expires", expires)
	if st.RunEndsAt != nil {
		row("pauses", humanUntil(st.RunEndsAt.Sub(now))+" at the latest, unless it is called; the next command wakes it")
	}
	for _, p := range st.Jobs {
		row(fmt.Sprintf("job %d", p.PID), jobCommand(p))
	}
	if st.Jobs != nil && len(st.Jobs) == 0 {
		row("jobs", "none running")
	}
	return tw.Flush()
}
