package guest

import "golang.org/x/sys/unix"

func listProcs() []procStat {
	const stopped, zombie = 4, 5 // SSTOP and SZOMB in <sys/proc.h>
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil
	}
	out := make([]procStat, 0, len(procs))
	for _, p := range procs {
		st := procStat{pid: int(p.Proc.P_pid), ppid: int(p.Eproc.Ppid), pgrp: int(p.Eproc.Pgid), state: 'S'}
		switch p.Proc.P_stat {
		case stopped:
			st.state = 'T'
		case zombie:
			st.state = 'Z'
		}
		out = append(out, st)
	}
	return out
}

// listGroups: one call returns every process, whatever the groups.
func listGroups(map[int]bool) []procStat { return listProcs() }
