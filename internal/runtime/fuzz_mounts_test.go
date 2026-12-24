package runtime

import (
	"strings"
	"testing"
)

// FuzzCgroupMount writes /proc/mounts as the kernel does, around any mount
// point, and looks for the writable cgroup2 in it.
func FuzzCgroupMount(f *testing.F) {
	f.Add("/sys/fs/cgroup", "rw,nosuid", "proc /proc proc rw 0 0\n")
	f.Add("/sys/fs/cgroup", "ro,nosuid", "")
	f.Add("/mnt/my cgroup", "rw", "tmpfs / tmpfs rw 0 0\n")
	f.Add("/mnt/a\\040b\n\t#", "rw,noro", "")
	f.Fuzz(func(t *testing.T, at, opts, others string) {
		if !strings.HasPrefix(at, "/") || strings.ContainsAny(opts, " \n\\") || strings.Contains(others, "cgroup2") {
			return
		}
		escaped := strings.NewReplacer(" ", `\040`, "\t", `\011`, "\n", `\012`, "\\", `\134`, "#", `\043`).Replace(at)
		mounts := others
		if mounts != "" && !strings.HasSuffix(mounts, "\n") {
			mounts += "\n"
		}
		got := writableCgroup2(mounts + "cgroup2 " + escaped + " cgroup2 " + opts + " 0 0\n")
		want := at
		for _, o := range strings.Split(opts, ",") {
			if o == "ro" {
				want = ""
			}
		}
		if got != want {
			t.Fatalf("got %q, want %q (options %q)", got, want, opts)
		}
	})
}
