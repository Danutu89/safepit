package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
)

const previewUsage = "usage: sp preview [--json] [--url URL] <id> <port>"

// cmdPreview is `sp preview`: the URL of a server that listens in a sandbox.
func cmdPreview(args []string) error {
	fs, urlFlag := apiFlags("preview", previewUsage,
		"Prints the URL that opens a port of a sandbox in a browser. The server in the sandbox",
		"must listen on that port; who has the URL can open it.")
	jsonOut := fs.Bool("json", false, "print id, port and url as JSON")
	rest, err := parseJobFlags(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(rest) != 2 {
		return errors.New(previewUsage)
	}
	id := rest[0]
	port, err := strconv.Atoi(rest[1])
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("bad port %q: want a number from 1 to 65535, as in sp preview %s 3000", rest[1], id)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	u, err := c.PreviewURL(context.Background(), id, port)
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		return writeJSON(cliOut, struct {
			ID   string `json:"id"`
			Port int    `json:"port"`
			URL  string `json:"url"`
		}{id, port, u})
	}
	_, err = fmt.Fprintln(cliOut, sanitizeCell(u))
	return err
}
