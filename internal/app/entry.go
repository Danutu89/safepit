package app

import (
	"errors"
	"sync/atomic"

	"github.com/Danutu89/safepit/internal/entrycheck"
	"github.com/Danutu89/safepit/internal/node"
)

// nodeEntry is whether the node of cfg may take sandboxes, by what sp node check
// wrote in its data directory. It is read each time, so that a node opens by
// itself once the test passed.
func nodeEntry(cfg *Config, runtime string) (func(cpu string) node.Entry, error) {
	if err := entrycheck.ValidLevel(cfg.EntryCheck); err != nil {
		return nil, err
	}
	needed := cfg.EntryCheck != "" && cfg.EntryCheck != entrycheck.Off
	if needed && runtime == "local" {
		return nil, errors.New("--entry-check: the runtime local has no isolation, and never passes")
	}
	machine := entrycheck.Machine()
	var said atomic.Pointer[string]
	return func(cpu string) node.Entry {
		r, err := entrycheck.Load(cfg.DataDir)
		if err == nil {
			err = r.Covers(cfg.EntryCheck, machine, runtime, cpu)
		} else if !needed {
			err = nil
		}
		why := ""
		if err != nil {
			why = err.Error()
		}
		if old := said.Swap(&why); old == nil && why != "" || old != nil && *old != why {
			if why != "" {
				cfg.Logger.Warn("the node is closed: it takes no new sandboxes until sp node check passes", "why", why)
			} else {
				cfg.Logger.Info("the node is open: it passed its entry test")
			}
		}
		e := node.Entry{Closed: err != nil}
		if r.Machine == machine { // in a copy of the disk it is another port
			e.PortMbps = r.PortMbps
		}
		return e
	}, nil
}
