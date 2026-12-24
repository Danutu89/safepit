// Command safepit-bench measures a real sp server over HTTP. It is a development
// tool: releases do not contain it. docs/PERFORMANCE.md says how to use it.
package main

import (
	"fmt"
	"os"
)

const usage = `safepit-bench measures a real sp server over HTTP.

  safepit-bench run [flags]                 run the scenarios, write a JSON report
  safepit-bench compare [flags] OLD NEW     compare two reports (comma-separated lists are pooled)
  safepit-bench show FILE                   print a report as a table

"serve" and "guest" are started by "run" itself.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	args := os.Args[2:]
	switch os.Args[1] {
	case "run":
		err = cmdRun(args)
	case "compare":
		err = cmdCompare(args, os.Stdout)
	case "show":
		err = cmdShow(args, os.Stdout)
	case "serve":
		err = cmdServe(args)
	case "guest":
		err = cmdGuest(args)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "safepit-bench:", err)
		os.Exit(1)
	}
}
