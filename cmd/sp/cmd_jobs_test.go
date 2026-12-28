package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// jobsCLI is `sp jobs`.
func jobsCLI(t *testing.T, args ...string) (code int, out, errOut string, err error) {
	t.Helper()
	out, errOut, err = runCLI(t, "", func() (err error) { code, err = cmdJobs(args); return err })
	return code, out, errOut, err
}

func startJobCLI(t *testing.T, id, shell string) string {
	t.Helper()
	code, out, errOut, err := runExecCLI(t, "", []string{"--background", "--shell", shell, id})
	job := strings.TrimSuffix(out, "\n")
	if n, perr := strconv.Atoi(job); err != nil || code != 0 || perr != nil || n < 1 {
		t.Fatalf("exec --background: %d %q %q %v", code, out, errOut, err)
	}
	return job
}

func TestJobs(t *testing.T) {
	old := jobsPoll
	jobsPoll = 5 * time.Millisecond
	t.Cleanup(func() { jobsPoll = old })
	a := startCLIApp(t)
	loginCLI(t, a)
	id := createCLI(t)
	_, c, err := cliConnect("")
	if err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := jobsCLI(t, "logs", id); err == nil || !strings.Contains(err.Error(), "has no jobs") {
		t.Fatalf("logs without a job: %v", err)
	}
	// The command after -- needs no shell.
	code, out, _, err := runExecCLI(t, "", []string{"--background", id, "--", "sh", "-c", "echo to-stdout; echo to-stderr >&2; until [ -e go ]; do sleep 0.01; done; echo last; exit 7"})
	if err != nil || code != 0 {
		t.Fatalf("%d %v", code, err)
	}
	job := strings.TrimSpace(out)
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		_, out, _, err := jobsCLI(t, "logs", id, job)
		if err != nil {
			t.Fatal(err)
		}
		if out == "to-stdout\nto-stderr\n" {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the log is %q", out)
		}
	}
	if _, out, _, err := jobsCLI(t, "ls", id); err != nil || !strings.HasPrefix(out, "JOB") || !strings.Contains(out, job+" ") || !strings.Contains(out, "running") {
		t.Fatalf("ls: %q %v", out, err)
	}

	// Who follows gets the rest, and stops when the job does.
	type result struct {
		code int
		out  string
		err  error
	}
	followed := make(chan result, 1)
	go func() {
		code, out, _, err := jobsCLI(t, "logs", "-f", id)
		followed <- result{code, out, err}
	}()
	time.Sleep(20 * time.Millisecond) // more often than not it reads twice
	if err := c.WriteFile(t.Context(), id, "go", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if r := <-followed; r.err != nil || r.code != 0 || r.out != "to-stdout\nto-stderr\nlast\n" {
		t.Fatalf("logs -f: %+v", r)
	}
	if code, out, _, err := jobsCLI(t, "wait", id, job); code != 7 || out != "" || err != nil {
		t.Fatalf("wait: %d %q %v", code, out, err)
	}

	long := startJobCLI(t, id, "sleep 300")
	if _, _, _, err := jobsCLI(t, "kill", id); err == nil {
		t.Fatal("kill without a job")
	}
	if _, _, _, err := jobsCLI(t, "kill", id, long); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut, err := jobsCLI(t, "wait", id, long); code != 137 || err != nil || !strings.Contains(errOut, "was killed") {
		t.Fatalf("wait for a killed one: %d %q %v", code, errOut, err)
	}
	_, out, _, err = jobsCLI(t, "ls", "--json", id)
	var list []proto.Process
	if err != nil || json.Unmarshal([]byte(out), &list) != nil || len(list) != 2 || strconv.Itoa(list[0].PID) != job || list[0].ExitCode != 7 {
		t.Fatalf("ls --json: %s %v", out, err)
	}

	// Without a number: all that still run, and the first code that isn't 0.
	startJobCLI(t, id, "sleep 0.1")
	startJobCLI(t, id, "sleep 0.1; exit 4")
	if code, _, _, err := jobsCLI(t, "wait", id); code != 4 || err != nil {
		t.Fatalf("wait for all: %d %v", code, err)
	}
	if code, _, _, err := jobsCLI(t, "wait", id); code != 0 || err != nil {
		t.Fatalf("wait for none: %d %v", code, err)
	}
	for _, args := range [][]string{{}, {"stop", id}, {"ls"}, {"logs", id, "x"}, {"wait", id, "99999999"}, {"ls", id, "1"}, {"logs", "sb-none"}} {
		if code, _, _, err := jobsCLI(t, args...); err == nil || code == 0 {
			t.Errorf("%v: %d, no error", args, code)
		}
	}
	for _, args := range [][]string{{"--background", "-t", id, "--", "true"}, {"--background", "--timeout", "5s", id, "--", "true"}} {
		if _, _, _, err := runExecCLI(t, "", args); err == nil || !strings.Contains(err.Error(), "--background goes with neither") {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestStateOfAJob(t *testing.T) {
	for want, p := range map[string]proto.Process{
		"running": {Running: true}, "exited 0": {}, "exited 3": {ExitCode: 3}, "killed": {ExitCode: -1},
	} {
		if got := jobState(p); got != want {
			t.Errorf("%+v: %q, want %q", p, got, want)
		}
	}
	if got := jobCommand(proto.Process{Cmd: []string{"/bin/sh", "-c", "a | b\x1b[31m\nc"}}); strings.ContainsAny(got, "\x1b\n") || !strings.HasPrefix(got, "a | b") {
		t.Errorf("%q", got)
	}
}
