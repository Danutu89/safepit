package guest

import (
	"os"
	"strings"
	"testing"
)

func TestMemAvailable(t *testing.T) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		t.Fatal(err)
	}
	if available, total := memAvailable(b); available == 0 || total < available {
		t.Errorf("available %d of %d", available, total)
	}
}

func TestLockProgram(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: the limit on locked memory is lower than this program")
	}
	if err := lockProgram(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("/proc/self/smaps")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), " lo ") && !strings.Contains(string(b), " lf ") {
		t.Error("no part of the program is locked")
	}
}
