package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

const webhookUse = `usage: sp webhook create [--events LIST] [--description TEXT] <url>
       sp webhook ls [--json]
       sp webhook set [--url-to URL] [--events LIST] [--description TEXT] [--enable | --disable] <id>
       sp webhook rotate|test|rm <id>
       sp webhook deliveries [--limit N] [--json] <id>
       sp webhook retry <id> <delivery-id>
All of them take --url URL, the gateway.`

// cmdWebhook manages the URLs that are told what happens to sandboxes.
func cmdWebhook(args []string) error {
	if len(args) == 0 {
		return errors.New(webhookUse)
	}
	name, args := args[0], args[1:]
	want := map[string]int{"create": 1, "ls": 0, "set": 1, "rotate": 1, "test": 1, "rm": 1, "deliveries": 1, "retry": 2}
	n, ok := want[name]
	if !ok {
		if name == "-h" || name == "--help" || name == "help" {
			fmt.Fprintln(cliErr, webhookUse)
			return nil
		}
		return fmt.Errorf("unknown webhook command %q\n%s", name, webhookUse)
	}

	fs := cliFlagSet("webhook " + name)
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	var events, description, to string
	var enable, disable, jsonOut bool
	limit := 20
	if name == "create" || name == "set" {
		fs.StringVar(&events, "events", "", "comma-separated events, or all: "+strings.Join(proto.WebhookEvents, ", "))
		fs.StringVar(&description, "description", "", "a note for you")
	}
	switch name {
	case "set":
		fs.StringVar(&to, "url-to", "", "send to this URL from now on")
		fs.BoolVar(&enable, "enable", false, "send again, first what waited")
		fs.BoolVar(&disable, "disable", false, "send nothing until --enable")
	case "ls", "deliveries":
		fs.BoolVar(&jsonOut, "json", false, "print JSON")
	}
	if name == "deliveries" {
		fs.IntVar(&limit, "limit", limit, "how many, the newest first")
	}
	fs.Usage = func() {
		fmt.Fprintln(cliErr, webhookUse)
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != n {
		return errors.New(webhookUse)
	}
	if enable && disable {
		return errors.New("--enable and --disable exclude each other")
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx, id := context.Background(), fs.Arg(0)
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })

	switch name {
	case "create":
		var h proto.Webhook
		if h, err = c.CreateWebhook(ctx, proto.CreateWebhookRequest{URL: id, Events: eventList(events), Description: description}); err == nil {
			fmt.Fprintln(cliOut, sanitizeCell(h.ID))
			printWebhookSecret(h)
		}
	case "ls":
		var list []proto.Webhook
		if list, err = c.ListWebhooks(ctx); err == nil {
			err = printWebhooks(list, jsonOut)
		}
	case "set":
		var req proto.UpdateWebhookRequest
		if given["url-to"] {
			req.URL = &to
		}
		if given["description"] {
			req.Description = &description
		}
		if given["events"] {
			l := eventList(events)
			req.Events = &l
		}
		if enable || disable {
			req.Disabled = &disable
		}
		if req == (proto.UpdateWebhookRequest{}) {
			return errors.New("nothing to change: give --url-to, --events, --description, --enable or --disable")
		}
		_, err = c.UpdateWebhook(ctx, id, req)
	case "rotate":
		var h proto.Webhook
		if h, err = c.RotateWebhook(ctx, id); err == nil {
			printWebhookSecret(h)
			if h.PreviousSecretExpiresAt != nil {
				fmt.Fprintf(cliErr, "The old secret signs too until %s.\n", h.PreviousSecretExpiresAt.Local().Format(time.DateTime))
			}
		}
	case "test":
		err = testWebhook(ctx, c, id)
	case "rm":
		err = c.DeleteWebhook(ctx, id)
	case "deliveries":
		var list []proto.WebhookDelivery
		if list, err = c.ListDeliveries(ctx, id, limit); err == nil {
			err = printDeliveries(list, jsonOut)
		}
	case "retry":
		var d proto.WebhookDelivery
		if d, err = c.RetryDelivery(ctx, id, fs.Arg(1)); err == nil {
			fmt.Fprintln(cliOut, sanitizeCell(d.State))
		}
	}
	return cliError(base, err)
}

// eventList splits --events; "all" is every one, also those to come.
func eventList(v string) []string {
	out := []string{}
	for _, e := range strings.Split(v, ",") {
		if e = strings.TrimSpace(e); e != "" && e != "all" {
			out = append(out, e)
		}
	}
	return out
}

func printWebhookSecret(h proto.Webhook) {
	fmt.Fprintln(cliErr, "Check the signatures with this secret. It is not shown again:")
	fmt.Fprintln(cliOut, sanitizeCell(h.Secret))
}

// webhookTestWait is how long sp webhook test waits for the answer.
var webhookTestWait = 15 * time.Second

func testWebhook(ctx context.Context, c *client.Client, id string) error {
	d, err := c.TestWebhook(ctx, id)
	if err != nil {
		return err
	}
	for end := time.Now().Add(webhookTestWait); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		list, err := soon(ctx, func(ctx context.Context) ([]proto.WebhookDelivery, error) { return c.ListDeliveries(ctx, id, 100) })
		if err != nil {
			return err
		}
		for _, got := range list {
			switch {
			case got.ID != d.ID || got.State == "pending" && got.Error == "":
			case got.State == "delivered":
				fmt.Fprintf(cliOut, "delivered (http %d)\n", got.Status)
				return nil
			default:
				return fmt.Errorf("the test did not arrive: %s", got.Error)
			}
		}
	}
	return fmt.Errorf("no answer after %s: see sp webhook deliveries %s", webhookTestWait, id)
}

func printWebhooks(list []proto.Webhook, asJSON bool) error {
	if asJSON {
		return writeJSON(cliOut, list)
	}
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATE\tEVENTS\tURL\tDESCRIPTION")
	for _, h := range list {
		state, events := "enabled", "all"
		if h.Disabled {
			state = "disabled"
		}
		if len(h.Events) > 0 {
			events = strings.Join(h.Events, ",")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", sanitizeCell(h.ID), state, sanitizeCell(events), sanitizeCell(h.URL), sanitizeCell(h.Description))
	}
	return tw.Flush()
}

func printDeliveries(list []proto.WebhookDelivery, asJSON bool) error {
	if asJSON {
		return writeJSON(cliOut, list)
	}
	now := time.Now()
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tEVENT\tSANDBOX\tSTATE\tATTEMPTS\tAGE\tLAST ANSWER")
	for _, d := range list {
		answer, sandbox := d.Error, d.SandboxID
		if answer == "" && d.Status != 0 {
			answer = fmt.Sprintf("http %d", d.Status)
		}
		if sandbox == "" {
			sandbox = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n", sanitizeCell(d.ID), sanitizeCell(d.Type), sanitizeCell(sandbox), sanitizeCell(d.State), d.Attempts,
			humanDuration(now.Sub(d.CreatedAt)), sanitizeCell(answer))
	}
	return tw.Flush()
}
