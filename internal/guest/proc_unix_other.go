//go:build unix && !linux

package guest

// killTree ends the process group of pid. Without /proc, what its members
// started in sessions of their own isn't looked for: a sandbox is always Linux,
// only the local runtime runs here.
func killTree(pid int) { killGroup(pid) }

// fionread asks how much there is to read; golang.org/x/sys/unix has no name for it.
const fionread = 0x4004667f
