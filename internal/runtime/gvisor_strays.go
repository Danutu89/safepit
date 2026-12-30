package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// runsc create and restore start the sandbox and its gofer first, and write the
// state file last. runsc delete knows a container only by that file: when runsc
// was killed before (its caller went away, or systemd killed the node's unit),
// delete finds nothing and says that all is well, and the processes stay, in
// cgroups of their own and in no list. A runsc that outlives its node is the
// other half: it writes the file after the next node has cleared the directory.
//
// So before a delete that must leave nothing, killStrays ends the processes
// themselves. It may only ever touch this node's: gvStrays says which these are.

// gvOverlayFlag, with the sandbox's directory, is in the command line of every
// runsc process of a sandbox, see gvInst.args.
const gvOverlayFlag = "--overlay2=root:dir="

// gvStrays recognizes the processes of runsc that run a sandbox of one node.
type gvStrays struct {
	dataDir string // of this node, which holds its lock
	runsc   string // the file, without symlinks
}

func (g *GVisor) strays() (gvStrays, error) {
	bin, err := filepath.EvalSymlinks(g.Runsc)
	if err != nil {
		return gvStrays{}, err
	}
	return gvStrays{dataDir: g.DataDir, runsc: bin}, nil
}

// owner returns the sandbox named by a command line, as /proc shows it: the one
// whose overlay is at <dataDir>/<id>/overlay. Empty: none of this node's.
func (s gvStrays) owner(cmdline string) string {
	for _, arg := range strings.Split(cmdline, "\x00") {
		if rest, ok := strings.CutPrefix(arg, gvOverlayFlag+s.dataDir+"/"); ok {
			if id, _, ok := strings.Cut(rest, "/overlay,"); ok && checkID(id) == nil {
				return id
			}
		}
	}
	return ""
}

// runs says whether exe, the target of /proc/<pid>/exe, is this node's runsc or
// a program of its own: the sandbox is gvisor-bin/gvisor_sentry, beside runsc.
// An upgrade deletes the file under a process that runs it.
func (s gvStrays) runs(exe string) bool {
	exe = strings.TrimSuffix(exe, " (deleted)")
	return exe == s.runsc || filepath.Dir(exe) == filepath.Join(filepath.Dir(s.runsc), "gvisor-bin")
}

// removeEmptyCgroup removes the cgroup that runsc made for a sandbox and, without
// a state file, doesn't remove. The kernel refuses while a process is in it.
func (g *GVisor) removeEmptyCgroup(id string) {
	if checkID(id) != nil {
		return
	}
	root := filepath.Join("/", g.hostRoot, "sys/fs/cgroup")
	dirs := []string{filepath.Join(root, id)}
	if _, err := os.Stat(filepath.Join(root, "cgroup.controllers")); err != nil { // cgroup v1
		dirs, _ = filepath.Glob(filepath.Join(root, "*", id))
	}
	end := time.Now().Add(time.Second)
	for _, dir := range dirs {
		// A process that was just killed is in it a moment more.
		for syscall.Rmdir(dir) == syscall.EBUSY && time.Now().Before(end) {
			time.Sleep(gvPollInterval)
		}
	}
}
