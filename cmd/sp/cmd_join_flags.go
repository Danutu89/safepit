package main

import (
	"flag"
	"os"
	"time"
)

// joinFlags are the flags of sp join: addNodeFlags has those that sp server
// shares. sp node check takes the same ones, so that it tests the node as its
// unit starts it.
type joinFlags struct {
	commonFlags
	shutdownTimeout *time.Duration
	entryCheck      *string
}

func addJoinFlags(fs *flag.FlagSet) *joinFlags {
	var c joinFlags
	addNodeFlags(fs, &c.commonFlags)
	c.joinToken = fs.String("token", os.Getenv("SAFEPIT_JOIN_TOKEN"), "join token printed by `sp server`")
	hideEnv(fs, "token", "SAFEPIT_JOIN_TOKEN")
	c.advertise = fs.String("advertise-url", "", "direct mode: URL the gateway dials (default: outbound tunnel)")
	c.listen = fs.String("listen", ":7070", "direct mode listen address")
	c.shutdownTimeout = fs.Duration("shutdown-timeout", 30*time.Second, "how long running commands may take to finish at a stop (0 = don't wait)")
	c.entryCheck = fs.String("entry-check", "", "off | short | full: the test (sp node check) that this machine has to pass before it takes sandboxes; until then it joins, and stays closed (default: off)")
	return &c
}
