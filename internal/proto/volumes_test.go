package proto

import (
	"strings"
	"testing"
)

func TestCheckVolumePath(t *testing.T) {
	for _, p := range []string{"/data", "/srv/www", "/var/lib/mysql", "/home/dev/site", "/workspace", "/etcetera", "/data dir", "/date/ș"} {
		if err := CheckVolumePath(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"", "data", "./data", "/", "//", "/data/", "/a//b", "/a/../b", "/a/..", "/..", "/data/.", "/a\x00b", "/a\nb", "/a\x7f", "/a\xff",
		"/etc", "/etc/x", "/proc/self", "/sys", "/dev/shm", "/run", "/usr/local", "/bin", "/sbin/guest-agent", "/lib64", "/boot", "/" + strings.Repeat("a", 255)} {
		if err := CheckVolumePath(p); err == nil {
			t.Errorf("%q is accepted", p)
		}
	}
}
