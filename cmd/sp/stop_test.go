package main

import (
	"flag"
	"strings"
	"testing"
	"time"
)

// --drain-delay and --drain-timeout would do nothing without --ha, and whoever
// sets them counts on them.
func TestDrainFlagsNeedHA(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ha   bool
		want string
	}{
		{nil, false, ""},
		{[]string{"--drain-delay=1s"}, false, "--drain-delay needs --ha"},
		{[]string{"--drain-timeout=1h"}, false, "--drain-timeout needs --ha"},
		{[]string{"--drain-delay=0", "--drain-timeout=1h"}, true, ""},
	} {
		fs := flag.NewFlagSet("server", flag.ContinueOnError)
		delay := fs.Duration("drain-delay", 15*time.Second, "")
		timeout := fs.Duration("drain-timeout", 0, "")
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		err := checkDrain(fs, tc.ha, *delay, *timeout)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.want)) {
			t.Errorf("%q with ha=%v: %v, want %q", tc.args, tc.ha, err, tc.want)
		}
	}
}
