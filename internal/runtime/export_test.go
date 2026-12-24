package runtime

import "os/exec"

// OpenOnLinux is Open on a Linux machine with a working /dev/kvm, whatever
// the test runs on. Programs are still looked up in PATH.
func OpenOnLinux(pref, dataDir string, opts Options, euid int, mounts string) (Runtime, error) {
	return open(pref, dataDir, opts, machine{goos: "linux", euid: euid, mounts: mounts,
		newFirecracker: func(vms string) (*Firecracker, error) {
			bin, err := exec.LookPath("firecracker")
			return &Firecracker{Binary: bin, DataDir: vms}, err
		}})
}
