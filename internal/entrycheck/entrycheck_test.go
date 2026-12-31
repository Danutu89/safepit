package entrycheck

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCovers(t *testing.T) {
	full := Result{Level: Full, Passed: true, At: time.Now(), Machine: "m", Runtime: "firecracker", CPU: "T2"}
	short, failed := full, full
	short.Level, failed.Passed = Short, false
	for name, c := range map[string]struct {
		r                  Result
		level, machine, rt string
		cpu                string
		open               bool
	}{
		"no test needed":       {Result{}, Off, "m", "local", "", true},
		"left out":             {Result{}, "", "m", "local", "", true},
		"never ran":            {Result{}, Short, "m", "firecracker", "T2", false},
		"passed":               {full, Full, "m", "firecracker", "T2", true},
		"full does for short":  {full, Short, "m", "firecracker", "T2", true},
		"short is not enough":  {short, Full, "m", "firecracker", "T2", false},
		"short":                {short, Short, "m", "firecracker", "T2", true},
		"failed":               {failed, Short, "m", "firecracker", "T2", false},
		"a copy of the disk":   {full, Full, "other", "firecracker", "T2", false},
		"another runtime":      {full, Full, "m", "gvisor", "T2", false},
		"moved to another CPU": {full, Full, "m", "firecracker", "T2A", false},
	} {
		if err := c.r.Covers(c.level, c.machine, c.rt, c.cpu); (err == nil) != c.open {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFile(t *testing.T) {
	dir := t.TempDir()
	if r, err := Load(dir); err != nil || !r.At.IsZero() {
		t.Fatalf("without a file: %+v %v", r, err)
	}
	want := Result{Level: Full, Passed: true, At: time.Now().UTC(), PortMbps: 940, Checks: []Check{{"disk", OK, "fast"}}}
	if err := Save(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil || !got.Passed || got.PortMbps != 940 || len(got.Checks) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	st, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", st.Mode(), err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".*")); len(left) > 0 {
		t.Errorf("left %v", left)
	}
	// One that is cut off says nothing, least of all that the node is good.
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(`{"passed":true,`), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := Load(dir); err == nil || r.Passed {
		t.Fatalf("half a file: %+v %v", r, err)
	}
}
