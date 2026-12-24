package main

import (
	"bytes"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// Every process of the machine can read the arguments of a command, so the
// join command `sp server` tells people to paste keeps the token out of them.
func TestServerPrintsJoinCommandWithoutTokenInArgv(t *testing.T) {
	a := startCLIApp(t)
	var out bytes.Buffer
	printServerInfo(&out, a, "")
	m := regexp.MustCompile(`(?m)^  add a VPS: (.*)$`).FindStringSubmatch(out.String())
	if m == nil {
		t.Fatal("no join command printed")
	}
	// What a shell hands to Safepit when the line is pasted.
	got, err := exec.Command("sh", "-c", `sp() { echo "$*"; echo "$SAFEPIT_JOIN_TOKEN"; }; `+m[1]).Output()
	if err != nil {
		t.Fatal(err)
	}
	argv, token, _ := strings.Cut(strings.TrimSpace(string(got)), "\n")
	if strings.Contains(argv, a.JoinToken) {
		t.Fatal("the pasted join command has the token in argv")
	}
	if argv != "join "+a.URL || token != a.JoinToken {
		t.Fatalf("pasted join command: argv %q, right token in the environment: %t", argv, token == a.JoinToken)
	}
}
