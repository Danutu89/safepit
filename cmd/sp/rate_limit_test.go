package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// `sp server` ends with an error for a rate limit that would not limit
// anything, instead of serving without one. The flag package itself takes NaN.
func TestServerRefusesUnusableRateLimit(t *testing.T) {
	for _, args := range [][]string{
		{"--rate-limit=NaN"},
		{"--rate-limit=Inf"},
		{"--rate-limit=-1"},
		{"--rate-burst=20"},
	} {
		t.Run(args[0], func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			dir := t.TempDir()
			c := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSafepitHelper$")
			c.Env = append(os.Environ(), "HOME="+dir, "TMPDIR="+dir, "SAFEPIT_TEST_ARGS="+strings.Join(append([]string{
				"server", "--role=gateway", "--listen=127.0.0.1:0", "--store=memory", "--data-dir=" + dir}, args...), "\n"))
			out, err := c.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatal("the server started")
			}
			flag, _, _ := strings.Cut(args[0], "=")
			if c.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), "sp: "+flag+" ") {
				t.Errorf("%v, want exit status 1 and an error about %s; output:\n%s", err, flag, out)
			}
		})
	}
}
