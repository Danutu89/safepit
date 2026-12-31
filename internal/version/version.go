// Package version holds the one version every program of this repository
// reports: `sp version`, /healthz, MCP, the nodes and the guest agents.
package version

import (
	"runtime/debug"
	"sync"
	"time"
)

// Version is what a build without VERSION= reports. A var, not a const: make
// sets it with -X when VERSION is given, as a release does from its tag.
var Version = "0.1.0"

// BuiltAt is the RFC 3339 time that Built returns, where the Go toolchain can't
// know it: a build outside of the repository sets it with -X.
var BuiltAt string

// Built is when the code of this program was committed, zero when nobody knows.
// `go build` in the repository writes it into the program.
func Built() time.Time {
	at := BuiltAt
	if at == "" {
		at = commitTime()
	}
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

var commitTime = sync.OnceValue(func() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.time" {
				return s.Value
			}
		}
	}
	return ""
})
