// Package entrycheck is what the entry test of a node (sp node check) found, in
// a file of its data directory. A node that needs the test stays closed for new
// sandboxes until the file says that this machine passed it.
package entrycheck

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// The levels of the test, and of what a node needs.
const (
	Off   = "off"   // the node needs no test
	Short = "short" // a machine of a customer: only that sandboxes work there
	Full  = "full"  // a machine for everybody's sandboxes
)

// FileName is the name of the file in the data directory of the node.
const FileName = "node-check.json"

// The outcomes of a Check. Only Fail closes the node.
const (
	OK   = "ok"
	Warn = "warn"
	Fail = "fail"
)

// Check is one line of the test.
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// Result is a test that ran to its end.
type Result struct {
	Level  string    `json:"level"`
	Passed bool      `json:"passed"`
	At     time.Time `json:"at"`
	// Machine, Runtime and CPU are what was tested: the file means nothing on
	// another machine, as in a copy of its disk.
	Machine string `json:"machine"`
	Runtime string `json:"runtime"`
	CPU     string `json:"cpu,omitempty"`
	// PortMbps is how fast the machine sends, 0 when nothing measured it.
	PortMbps int     `json:"port_mbps,omitempty"`
	Checks   []Check `json:"checks"`
}

// ValidLevel returns an error for a level that there isn't.
func ValidLevel(level string) error {
	switch level {
	case "", Off, Short, Full:
		return nil
	}
	return fmt.Errorf("unknown entry check %q (want %s, %s or %s)", level, Off, Short, Full)
}

// Machine names this machine, without telling its id.
func Machine() string {
	id, err := os.ReadFile("/etc/machine-id")
	if id = bytes.TrimSpace(id); err != nil || len(id) == 0 {
		return ""
	}
	sum := sha256.Sum256(append([]byte("safepit entry check "), id...))
	return hex.EncodeToString(sum[:8])
}

// Covers returns nil when r lets a node in that needs level, and else why not.
func (r Result) Covers(level, machine, runtime, cpu string) error {
	switch {
	case level == "" || level == Off:
		return nil
	case r.At.IsZero():
		return errors.New("the entry test has not run yet")
	case !r.Passed:
		return errors.New("the entry test failed")
	case level == Full && r.Level != Full:
		return errors.New("only the short entry test has run")
	case r.Machine != machine, r.Runtime != runtime, r.CPU != cpu:
		return errors.New("the entry test ran on another machine, CPU or runtime")
	}
	return nil
}

// Load reads the result in dataDir. Without one it is the zero Result.
func Load(dataDir string) (Result, error) {
	var r Result
	b, err := os.ReadFile(filepath.Join(dataDir, FileName))
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return Result{}, fmt.Errorf("%s: %w", filepath.Join(dataDir, FileName), err)
	}
	return r, nil
}

// Save writes r in dataDir, in one step: a node reads it at any time.
func Save(dataDir string, r Result) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dataDir, "."+FileName+"-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(append(b, '\n')); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dataDir, FileName))
}
